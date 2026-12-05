package gateway

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tidwall/gjson"

	"github.com/yetone/magpie/internal/codexsummary"
	"github.com/yetone/magpie/internal/provider"
)

// sealedCompactionSealer is a Responses upstream that seals reasoning,
// output-token-replay item seals, and compaction items under its own name,
// rejects any encrypted_content sealed by another name with 400
// invalid_encrypted_content, and optionally returns failStatus after a
// clean (foreign-free) request to force failover to the next candidate.
type sealedCompactionSealer struct {
	name       string
	failClean  int // if > 0, return this HTTP status (e.g. 503 or 429) once no foreign seal remains
	mu         sync.Mutex
	seenBodies []string
}

func (s *sealedCompactionSealer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	body := string(b)
	s.mu.Lock()
	s.seenBodies = append(s.seenBodies, body)
	failClean := s.failClean
	s.mu.Unlock()

	var q struct {
		Input []sealedItem `json:"input"`
	}
	_ = json.Unmarshal(b, &q)
	for _, it := range q.Input {
		if it.Enc != "" && !strings.HasPrefix(it.Enc, "sealed-by-"+s.name) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, `{"error":{"message":"The encrypted content for item could not be verified.","code":"invalid_encrypted_content"}}`)
			return
		}
	}
	if failClean > 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(failClean)
		io.WriteString(w, `{"error":{"message":"temporarily unavailable"}}`)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	io.WriteString(w, sse(
		`data: {"type":"response.created","response":{"id":"r1","model":"grok-4"}}`,
		`data: {"type":"response.output_item.done","output_index":0,"item":{"type":"reasoning","id":"rs_`+s.name+`","summary":[],"encrypted_content":"sealed-by-`+s.name+`-rs"}}`,
		`data: {"type":"response.output_text.delta","delta":"from `+s.name+`"}`,
		`data: {"type":"response.completed","response":{"id":"r1","usage":{"input_tokens":10,"output_tokens":2}}}`))
}

func (s *sealedCompactionSealer) requests() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := slices.Clone(s.seenBodies)
	s.seenBodies = nil
	return out
}

func resetSealTestState(t *testing.T) {
	t.Helper()
	fresh(t)
	refusedSeals.Lock()
	refusedSeals.m = map[string]sealsRefused{}
	refusedSeals.Unlock()
	sealedWho.Lock()
	sealedWho.m = map[[32]byte]sealing{}
	sealedWho.Unlock()
}

// When Candidate 0 (grokB) rejects grokA's seals and compaction, retries
// stripped, and then fails over (503) to Candidate 1 (grokA — the original
// sealer), grokA must still receive its own intact encrypted reasoning, item
// seal, and compaction so its same-account prompt cache and context stay
// intact.
func TestCrossAccountFailoverBackToSealerPreservesOwnSealsAndCompaction(t *testing.T) {
	resetSealTestState(t)
	a := &sealedCompactionSealer{name: "a"}
	b := &sealedCompactionSealer{name: "b", failClean: http.StatusServiceUnavailable}
	for _, u := range []struct {
		id string
		h  http.Handler
	}{{"groka", a}, {"grokb", b}} {
		up := httptest.NewServer(u.h)
		t.Cleanup(up.Close)
		if err := provider.Save(provider.Provider{
			ID:        u.id,
			Name:      u.id,
			Key:       "k-" + u.id,
			Models:    []string{"grok-4"},
			Responses: up.URL + "/v1",
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := provider.SaveGroup(provider.Group{
		Name:    "Grok",
		Members: []string{"grokb/grok-4", "groka/grok-4"},
		Routing: provider.Ordered,
	}); err != nil {
		t.Fatal(err)
	}

	s := New()
	payload := `{"model":"group/grok","stream":true,"input":[` +
		`{"type":"compaction","id":"cmp_a","encrypted_content":"sealed-by-a-cmp"},` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"continue"}]},` +
		`{"type":"reasoning","id":"rs_a","summary":[],"encrypted_content":"sealed-by-a-rs"},` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"next step"}]}` +
		`]}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/v1/responses", strings.NewReader(payload))
	req.Header.Set("session_id", "thread-preserve-a")
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "from a") {
		t.Fatalf("failover back to sealer: %d %s", rec.Code, rec.Body.String())
	}

	// grokB tried 3 times (initial -> withoutSeals -> withoutCompaction -> 503).
	bReqs := b.requests()
	if len(bReqs) != 3 {
		t.Fatalf("grokb attempts = %d, want 3 (initial 400, stripped seals 400 on compaction, stripped compaction 503)", len(bReqs))
	}
	// grokA (the original sealer) must receive its own intact seals & compaction.
	aReqs := a.requests()
	if len(aReqs) != 1 {
		t.Fatalf("groka attempts = %d, want 1", len(aReqs))
	}
	for _, want := range []string{"sealed-by-a-cmp", "sealed-by-a-rs"} {
		if !strings.Contains(aReqs[0], want) {
			t.Errorf("groka lost its own seal %q after grokb stripped body: %s", want, aReqs[0])
		}
	}
}

// When Candidate 0 (grokB) exhausts its foreign-seal retry ladder (resealed)
// and then fails over to Candidate 1 (grokC), grokC must start with a fresh
// per-candidate resealed state and intact body:
//   - On Responses, grokC keeps its own seal (via refuseOthers) while stripping
//     only grokA's foreign seal and foreign compaction.
//   - On non-Responses clients (Chat Completions carrying sealed reasoning into
//     a Responses group), grokC retries stripped and succeeds 200 instead of
//     hard-failing 400 because grokB left resealed == 3.
func TestCrossAccountThreeWayFailoverResetsResealedPerCandidate(t *testing.T) {
	t.Run("responses_3_way_keeps_target_own_seal_and_strips_foreign", func(t *testing.T) {
		resetSealTestState(t)
		b := &sealedCompactionSealer{name: "b", failClean: http.StatusTooManyRequests}
		c := &sealedCompactionSealer{name: "c"}
		for _, u := range []struct {
			id string
			h  http.Handler
		}{{"grokb", b}, {"grokc", c}} {
			up := httptest.NewServer(u.h)
			t.Cleanup(up.Close)
			if err := provider.Save(provider.Provider{
				ID:        u.id,
				Name:      u.id,
				Key:       "k-" + u.id,
				Models:    []string{"grok-4"},
				Responses: up.URL + "/v1",
			}); err != nil {
				t.Fatal(err)
			}
		}
		if err := provider.SaveGroup(provider.Group{
			Name:    "Grok3",
			Members: []string{"grokb/grok-4", "grokc/grok-4"},
			Routing: provider.Ordered,
		}); err != nil {
			t.Fatal(err)
		}
		// Record that grokc sealed sealed-by-c-rs earlier in this conversation.
		pc, err := provider.Find("grokc")
		if err != nil {
			t.Fatal(err)
		}
		noteSealed((candidate{p: *pc, model: "grok-4"}).vendor(), seals([]byte(`{"input":[{"type":"reasoning","id":"rs_c","encrypted_content":"sealed-by-c-rs"}]}`)))

		s := New()
		payload := `{"model":"group/grok3","stream":true,"input":[` +
			`{"type":"compaction","id":"cmp_a","encrypted_content":"sealed-by-a-cmp"},` +
			`{"type":"message","role":"user","content":[{"type":"input_text","text":"work"}]},` +
			`{"type":"reasoning","id":"rs_c","summary":[],"encrypted_content":"sealed-by-c-rs"},` +
			`{"type":"reasoning","id":"rs_a","summary":[],"encrypted_content":"sealed-by-a-rs"},` +
			`{"type":"message","role":"user","content":[{"type":"input_text","text":"continue"}]}` +
			`]}`
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/v1/responses", strings.NewReader(payload))
		req.Header.Set("session_id", "thread-3way-resp")
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), "from c") {
			t.Fatalf("3-way failover: %d %s", rec.Code, rec.Body.String())
		}
		cReqs := c.requests()
		if len(cReqs) == 0 {
			t.Fatalf("grokc was never called")
		}
		lastC := cReqs[len(cReqs)-1]
		if !strings.Contains(lastC, "sealed-by-c-rs") {
			t.Errorf("grokc lost its own valid seal sealed-by-c-rs after grokb failed over: %s", lastC)
		}
		if strings.Contains(lastC, "sealed-by-a-rs") || strings.Contains(lastC, "sealed-by-a-cmp") {
			t.Errorf("grokc winning request still carried foreign seals: %s", lastC)
		}
	})

	t.Run("chat_carried_reasoning_3_way_does_not_hard_fail_400", func(t *testing.T) {
		resetSealTestState(t)
		// grokb rejects even its own expired seal (forcing resealed 0 -> 1 -> 3)
		// then returns 503 once stripped, failing over to grokc.
		b := &sealedCompactionSealer{name: "nobody", failClean: http.StatusServiceUnavailable}
		c := &sealedCompactionSealer{name: "c"}
		for _, u := range []struct {
			id string
			h  http.Handler
		}{{"grokb", b}, {"grokc", c}} {
			up := httptest.NewServer(u.h)
			t.Cleanup(up.Close)
			if err := provider.Save(provider.Provider{
				ID:        u.id,
				Name:      u.id,
				Key:       "k-" + u.id,
				Models:    []string{"grok-4"},
				Responses: up.URL + "/v1",
			}); err != nil {
				t.Fatal(err)
			}
		}
		if err := provider.SaveGroup(provider.Group{
			Name:    "GrokChat",
			Members: []string{"grokb/grok-4", "grokc/grok-4"},
			Routing: provider.Ordered,
		}); err != nil {
			t.Fatal(err)
		}
		pb, _ := provider.Find("grokb")
		pc, _ := provider.Find("grokc")
		rsB := json.RawMessage(`{"type":"reasoning","id":"rs_b","summary":[],"encrypted_content":"sealed-by-b-expired"}`)
		rsC := json.RawMessage(`{"type":"reasoning","id":"rs_c","summary":[],"encrypted_content":"sealed-by-c-rs"}`)
		if h, ok := carriedSeal(Part{Kind: Thinking, Sealed: rsB, SealedBy: sealResponses}); ok {
			noteSealed((candidate{p: *pb, model: "grok-4"}).vendor(), [][32]byte{h})
		}
		if h, ok := carriedSeal(Part{Kind: Thinking, Sealed: rsC, SealedBy: sealResponses}); ok {
			noteSealed((candidate{p: *pc, model: "grok-4"}).vendor(), [][32]byte{h})
		}

		// Synthesize two tool calls carrying sealed reasoning: one attributed
		// to grokb (now rejected/expired there) and one sealed by grokc.
		carriedB := reasonedID("call_b", []json.RawMessage{rsB})
		carriedC := reasonedID("call_c", []json.RawMessage{rsC})
		chatBody, _ := json.Marshal(map[string]any{
			"model":  "group/grokchat",
			"stream": false,
			"messages": []any{
				map[string]any{"role": "user", "content": "check files"},
				map[string]any{
					"role": "assistant",
					"tool_calls": []any{
						map[string]any{
							"id":   carriedB,
							"type": "function",
							"function": map[string]any{
								"name":      "read_file",
								"arguments": `{"path":"b.go"}`,
							},
						},
					},
				},
				map[string]any{"role": "tool", "tool_call_id": carriedB, "content": "package b"},
				map[string]any{
					"role": "assistant",
					"tool_calls": []any{
						map[string]any{
							"id":   carriedC,
							"type": "function",
							"function": map[string]any{
								"name":      "read_file",
								"arguments": `{"path":"c.go"}`,
							},
						},
					},
				},
				map[string]any{"role": "tool", "tool_call_id": carriedC, "content": "package c"},
			},
		})
		s := New()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(string(chatBody)))
		req.Header.Set("x-session-id", "chat-3way-carried")
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), "from c") {
			t.Fatalf("chat carried 3-way failover = %d %s, want 200 from c", rec.Code, rec.Body.String())
		}
		gotC := c.requests()
		if len(gotC) != 2 {
			t.Fatalf("grokc attempts = %d, want 2 (initial 400 + retry keeping own seal)", len(gotC))
		}
		if !strings.Contains(gotC[1], "sealed-by-c-rs") || strings.Contains(gotC[1], "sealed-by-b-expired") {
			t.Errorf("grokc winning request = %s, want sealed-by-c-rs kept and sealed-by-b-expired stripped", gotC[1])
		}
	})
}

// Multi-key Anthropic provider failover: when Key B rejects Key A's bound
// thinking signature (400 Invalid signature in thinking block), Key B retries
// stripped and succeeds, while Key A's own thinking signature stays intact
// when routing returns to Key A (or fails over from Key B back to Key A).
func TestMultiKeyAnthropicFailoverIsolatesThinkingOwnerPerKey(t *testing.T) {
	fresh(t)
	var mu sync.Mutex
	keyADown := true
	keyBFailClean := false
	type seenReq struct {
		key  string
		sigs []string
	}
	var seen []seenReq

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		key := r.Header.Get("x-api-key")
		sigs := signatures(string(b))
		mu.Lock()
		seen = append(seen, seenReq{key: key, sigs: sigs})
		aDown := keyADown
		bFail := keyBFailClean
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		if key == "sk-ant-keyA" && aDown {
			w.WriteHeader(http.StatusServiceUnavailable)
			io.WriteString(w, `{"type":"error","error":{"type":"overloaded_error","message":"overloaded"}}`)
			return
		}
		// Each key only accepts its own thinking signatures.
		wantPrefix := "sig-keyA-"
		if key == "sk-ant-keyB" {
			wantPrefix = "sig-keyB-"
		}
		for mi, m := range gjson.GetBytes(b, "messages").Array() {
			for bi, blk := range m.Get("content").Array() {
				if blk.Get("type").String() == "thinking" {
					sig := blk.Get("signature").String()
					if !strings.HasPrefix(sig, wantPrefix) {
						w.WriteHeader(http.StatusBadRequest)
						msg := "messages." + jsonNumber(mi) + ".content." + jsonNumber(bi) + ": Invalid signature in thinking block. The block is bound to a different conversation."
						e, _ := json.Marshal(map[string]any{"type": "error", "error": map[string]any{"type": "invalid_request_error", "message": msg}})
						w.Write(e)
						return
					}
				}
			}
		}
		if key == "sk-ant-keyB" && bFail {
			w.WriteHeader(http.StatusServiceUnavailable)
			io.WriteString(w, `{"type":"error","error":{"type":"overloaded_error","message":"keyB down"}}`)
			return
		}
		io.WriteString(w, `{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-5","content":[{"type":"text","text":"ok from `+key+`"}],"stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":2}}`)
	}))
	t.Cleanup(up.Close)

	if err := provider.Save(provider.Provider{
		ID:        "ant",
		Name:      "Ant",
		Key:       "sk-ant-keyA",
		Keys:      []provider.KeyAccount{{Key: "sk-ant-keyB"}},
		Anthropic: up.URL,
		Models:    []string{"claude-opus-5-5"},
		Routing:   provider.Ordered,
	}); err != nil {
		t.Fatal(err)
	}

	body := `{"model":"ant/claude-opus-5-5","max_tokens":1024,"thinking":{"type":"adaptive"},"messages":[` +
		`{"role":"user","content":[{"type":"text","text":"hi"}]},` +
		`{"role":"assistant","content":[{"type":"thinking","thinking":"step 1","signature":"sig-keyA-1"},{"type":"text","text":"done"}]},` +
		`{"role":"user","content":[{"type":"text","text":"next"}]}` +
		`]}`
	s := New()

	// Turn 1: Key A is down -> fails over to Key B; Key B rejects sig-keyA-1,
	// retries without it, and succeeds.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(body))
	req.Header.Set("anthropic-version", "2023-06-01")
	req.Header.Set("x-claude-code-session-id", "sess-ant-1")
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "ok from sk-ant-keyB") {
		t.Fatalf("turn 1 failover to keyB: %d %s", rec.Code, rec.Body.String())
	}

	// Turn 2: Key A recovers and takes the next turn (Ordered puts Key A first;
	// expire Key A's rest so Ordered picks Key A immediately).
	noRests()
	mu.Lock()
	keyADown = false
	seen = nil
	mu.Unlock()
	sticks.Lock()
	for k, st := range sticks.m {
		st.at = st.at.Add(-2 * time.Hour)
		sticks.m[k] = st
	}
	sticks.Unlock()

	rec = httptest.NewRecorder()
	req = httptest.NewRequest("POST", "/v1/messages", strings.NewReader(body))
	req.Header.Set("anthropic-version", "2023-06-01")
	req.Header.Set("x-claude-code-session-id", "sess-ant-1")
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "ok from sk-ant-keyA") {
		t.Fatalf("turn 2 back on keyA: %d %s", rec.Code, rec.Body.String())
	}
	mu.Lock()
	got := slices.Clone(seen)
	mu.Unlock()
	if len(got) != 1 || got[0].key != "sk-ant-keyA" {
		t.Fatalf("turn 2 requests = %+v, want 1 request to sk-ant-keyA", got)
	}
	if !slices.Equal(got[0].sigs, []string{"sig-keyA-1"}) {
		t.Errorf("sk-ant-keyA received sigs %v, want [sig-keyA-1] preserved (keyB refusal poisoned keyA!)", got[0].sigs)
	}

	// Turn 3 (same-request failover from Key B -> Key A): put Key B first,
	// have Key B reject sig-keyA-2 and then 503 onto Key A. Key A must still
	// receive sig-keyA-2 intact on the same request.
	if err := provider.Save(provider.Provider{
		ID:        "ant",
		Name:      "Ant",
		Key:       "sk-ant-keyB",
		Keys:      []provider.KeyAccount{{Key: "sk-ant-keyA"}},
		Anthropic: up.URL,
		Models:    []string{"claude-opus-5-5"},
		Routing:   provider.Ordered,
	}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	keyBFailClean = true
	seen = nil
	mu.Unlock()

	body2 := strings.ReplaceAll(body, "sig-keyA-1", "sig-keyA-2")
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("POST", "/v1/messages", strings.NewReader(body2))
	req.Header.Set("anthropic-version", "2023-06-01")
	req.Header.Set("x-claude-code-session-id", "sess-ant-2")
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "ok from sk-ant-keyA") {
		t.Fatalf("same-request failover keyB->keyA: %d %s", rec.Code, rec.Body.String())
	}
	mu.Lock()
	got = slices.Clone(seen)
	mu.Unlock()
	if len(got) != 3 || got[2].key != "sk-ant-keyA" {
		t.Fatalf("same-request failover requests = %+v, want keyB 400, keyB 503, keyA 200", got)
	}
	if !slices.Equal(got[2].sigs, []string{"sig-keyA-2"}) {
		t.Errorf("same-request failover to sk-ant-keyA got sigs %v, want [sig-keyA-2]", got[2].sigs)
	}
}

func jsonNumber(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

// withoutUnreadable on foreign encrypted_content refusals naming a non-sealed
// item (message, function_call, web_search_call) must strip only its
// encrypted_content seal rather than dropping the whole message or tool call,
// must protect sealed NEW_TASK agent_messages, and must unpack Magpie's
// compaction_summary items into plain summary text.
func TestWithoutUnreadablePreservesNonSealedItemsAndCompactionSummary(t *testing.T) {
	t.Run("message_keeps_text_without_encrypted_content", func(t *testing.T) {
		body := []byte(`{"model":"gpt-5.5","input":[` +
			`{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]},` +
			`{"type":"message","id":"msg_123","role":"assistant","content":[{"type":"output_text","text":"the answer is 42"}],"encrypted_content":"gAAAA-foreign-msg"},` +
			`{"type":"message","role":"user","content":[{"type":"input_text","text":"thanks"}]}` +
			`]}`)
		msg := []byte(`{"error":{"code":"invalid_encrypted_content","message":"The encrypted content for item msg_123 could not be verified."}}`)
		got, ok := withoutUnreadable(body, msg)
		if !ok {
			t.Fatal("expected withoutUnreadable to handle msg_123")
		}
		if strings.Contains(string(got), "gAAAA-foreign-msg") {
			t.Errorf("encrypted_content still present: %s", got)
		}
		if !strings.Contains(string(got), "the answer is 42") {
			t.Errorf("assistant message was dropped instead of stripping encrypted_content: %s", got)
		}
	})

	t.Run("function_call_preserved_for_paired_output", func(t *testing.T) {
		body := []byte(`{"model":"gpt-5.5","input":[` +
			`{"type":"function_call","id":"fc_123","call_id":"c1","name":"shell","arguments":"{\"cmd\":\"ls\"}","encrypted_content":"gAAAA-foreign-fc"},` +
			`{"type":"function_call_output","call_id":"c1","output":"ok"}` +
			`]}`)
		msg := []byte(`{"error":{"code":"invalid_encrypted_content","message":"The encrypted content for item fc_123 could not be verified."}}`)
		got, ok := withoutUnreadable(body, msg)
		if !ok {
			t.Fatal("expected withoutUnreadable to handle fc_123")
		}
		if strings.Contains(string(got), "gAAAA-foreign-fc") {
			t.Errorf("encrypted_content still present: %s", got)
		}
		if !strings.Contains(string(got), `"call_id":"c1"`) || !strings.Contains(string(got), `"type":"function_call"`) {
			t.Errorf("function_call was dropped (orphaning function_call_output): %s", got)
		}
	})

	t.Run("agent_message_MESSAGE_redacted_and_NEW_TASK_protected", func(t *testing.T) {
		msgBody := []byte(`{"model":"gpt-5.5","input":[` +
			`{"type":"agent_message","id":"amsg_1","author":"/root/w","recipient":"/root","content":[{"type":"input_text","text":"Message Type: MESSAGE\nTask name: /root\nSender: /root/w\nPayload:\n"},{"type":"encrypted_content","encrypted_content":"gAAAA-msg-seal"}]}` +
			`]}`)
		errMsg := []byte(`{"error":{"code":"invalid_encrypted_content","message":"The encrypted content for item amsg_1 could not be verified."}}`)
		got, ok := withoutUnreadable(msgBody, errMsg)
		if !ok {
			t.Fatal("expected withoutUnreadable to redact sealed MESSAGE agent_message")
		}
		if strings.Contains(string(got), "gAAAA-msg-seal") || !strings.Contains(string(got), "left out") || !strings.Contains(string(got), "/root/w") {
			t.Errorf("MESSAGE agent_message not safely redacted: %s", got)
		}

		taskBody := []byte(`{"model":"gpt-5.5","input":[` +
			`{"type":"agent_message","id":"amsg_task","author":"/root","recipient":"/root/w","content":[{"type":"input_text","text":"Message Type: NEW_TASK\nTask name: /root/w\nPayload:\n"},{"type":"encrypted_content","encrypted_content":"gAAAA-task-seal"}]}` +
			`]}`)
		errTask := []byte(`{"error":{"code":"invalid_encrypted_content","message":"The encrypted content for item amsg_task could not be verified."}}`)
		if gotTask, ok := withoutUnreadable(taskBody, errTask); ok {
			t.Errorf("sealed NEW_TASK must not be dropped or stripped, got: %s", gotTask)
		}
	})

	t.Run("compaction_summary_magpie_unpacked_to_text", func(t *testing.T) {
		body, _ := json.Marshal(map[string]any{"model": "gpt-5.5", "input": []any{
			map[string]any{"type": "compaction_summary", "id": "cmp_magpie_2", "encrypted_content": codexsummary.Encrypted("kept the auth context")},
			map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": "go on"}}},
		}})
		msg := []byte(`{"error":{"code":"invalid_encrypted_content","message":"The encrypted content for item cmp_magpie_2 could not be verified."}}`)
		got, ok := withoutUnreadable(body, msg)
		if !ok {
			t.Fatal("expected withoutUnreadable to handle cmp_magpie_2")
		}
		if strings.Contains(string(got), "magpie1:") || !strings.Contains(string(got), "kept the auth context") {
			t.Errorf("compaction_summary not unpacked to plain summary: %s", got)
		}
	})

	t.Run("reasoning_not_found_still_dropped", func(t *testing.T) {
		body := []byte(`{"model":"gpt-5.5","input":[` +
			`{"type":"reasoning","id":"rs_99","summary":[],"encrypted_content":"gAAAA-r99"},` +
			`{"type":"message","role":"user","content":[{"type":"input_text","text":"go on"}]}` +
			`]}`)
		msg := []byte(`{"error":{"message":"Referenced reasoning item 'rs_99' was not found or has expired"}}`)
		got, ok := withoutUnreadable(body, msg)
		if !ok || strings.Contains(string(got), "rs_99") || !strings.Contains(string(got), "go on") {
			t.Errorf("not-found reasoning item: ok=%v got=%s", ok, got)
		}
	})
}

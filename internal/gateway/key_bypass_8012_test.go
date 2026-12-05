package gateway

import (
	"bytes"
	"encoding/base64"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yetone/magpie/internal/access"
	"github.com/yetone/magpie/internal/provider"
	"github.com/yetone/magpie/internal/settings"
)

func frontPost(h http.Handler, secret, path, body string, hdr ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	r.RemoteAddr = "192.0.2.9:5555"
	r.Host = "127.0.0.1:3425"
	r.Header.Set("Content-Type", "application/json")
	if secret != "" {
		r.Header.Set("Authorization", "Bearer "+secret)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		r.Header.Set(hdr[i], hdr[i+1])
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

// Regression for #8012 (part 1): codexDescription passed chose=true
// unconditionally to codexShaped, setting magpieChose(ctx) even when
// settings.CodexDescriptions was empty and the model came from the caller's
// body. A restricted gateway key could call any disallowed model or bound
// group simply by tagging the Responses request as thread_description.
func TestRestrictedKeyCodexDescriptionCannotBypassModels(t *testing.T) {
	fresh(t)
	wasWait := codexSideWait
	codexSideWait = time.Millisecond
	t.Cleanup(func() { codexSideWait = wasWait })
	plan := &fake{t: t, reply: sse(
		`data: {"id":"c1","choices":[{"index":0,"delta":{"content":"Plan description"}}]}`,
		`data: {"id":"c1","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":3}}`,
		`data: [DONE]`)}
	spare := &fake{t: t, reply: sse(
		`data: {"id":"c2","choices":[{"index":0,"delta":{"content":"Secret spare description"}}]}`,
		`data: {"id":"c2","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":4}}`,
		`data: [DONE]`)}
	twoProviders(t, plan, spare)
	if err := provider.SaveGroup(provider.Group{ID: "secret", Name: "Secret", Members: []string{"spare/m2"}, Routing: provider.Ordered}); err != nil {
		t.Fatal(err)
	}
	keys, secrets := newCaller(t, "Held", "Other")
	if _, err := access.Update("models-key", access.Change{Key: keys[0].ID, Models: []string{"plan/*"}}); err != nil {
		t.Fatal(err)
	}
	if err := provider.SaveGroup(provider.Group{ID: "bound", Name: "Bound", Members: []string{"plan/m1"}, Routing: provider.Ordered, Keys: []string{keys[1].ID}}); err != nil {
		t.Fatal(err)
	}

	h := New().Front()
	descBody := func(model string) string {
		return `{"model":"` + model + `","stream":true,"input":"Describe the thread","text":{"format":{"type":"json_schema","schema":{"type":"object","properties":{"description":{"type":"string","minLength":1}},"required":["description"]}}}}`
	}
	// With settings.CodexDescriptions unset, every Codex side-call kind on a
	// disallowed model or bound group must be refused 403 on both routes.
	for _, path := range []string{"/v1/responses", CodexPath + "/responses"} {
		for _, source := range []string{"thread_description", "thread_title", "thread_summary", "commit", "composer_predictions"} {
			for _, model := range []string{"spare/m2", "group/secret", "group/bound"} {
				w := frontPost(h, secrets[0], path, descBody(model),
					"x-codex-turn-metadata", `{"thread_source":"`+source+`"}`)
				if w.Code != http.StatusForbidden {
					t.Errorf("%s (%s) model=%s: got %d %s, want 403", path, source, model, w.Code, w.Body.String())
				}
			}
		}
	}
	if spare.calls != 0 {
		t.Fatalf("disallowed provider reached %d times", spare.calls)
	}

	// Allowed model still works for thread_description.
	w := frontPost(h, secrets[0], "/v1/responses", descBody("plan/m1"),
		"x-codex-turn-metadata", `{"thread_source":"thread_description"}`)
	if text, _ := outputText(t, w.Body.String()); w.Code != http.StatusOK || text != `{"description":"Plan description"}` {
		t.Fatalf("allowed thread_description: %d %s", w.Code, w.Body.String())
	}

	// When the owner explicitly sets settings.CodexDescriptions, magpie chose
	// that model for descriptions (matching CodexTitles / CodexPredictions).
	st := settings.Load()
	st.CodexDescriptions = "spare/m2"
	if err := settings.Save(st); err != nil {
		t.Fatal(err)
	}
	w = frontPost(h, secrets[0], "/v1/responses", descBody("plan/m1"),
		"x-codex-turn-metadata", `{"thread_source":"thread_description"}`)
	if text, _ := outputText(t, w.Body.String()); w.Code != http.StatusOK || text != `{"description":"Secret spare description"}` || spare.calls != 1 {
		t.Fatalf("owner-configured CodexDescriptions: %d %s (spare calls=%d)", w.Code, w.Body.String(), spare.calls)
	}
}

// Regression for #8012 (part 2): /v1/alpha/search (and /alpha/search and
// /backend-api/codex/alpha/search) fell through to alphaSearchHere -> webSearch
// whenever chatGPTSearchers/relaySearchers rejected a disallowed model, letting
// a restricted gateway key spend web-search APIs/models on forbidden or unknown
// models instead of returning 403/404.
func TestRestrictedKeyAlphaSearchCannotBypassModels(t *testing.T) {
	codexSignedIn(t, "spare@example.com")
	plan := &fake{t: t, ctype: "application/json", reply: `{"id":"from-plan","choices":[]}`}
	spare := &fake{t: t, ctype: "application/json", reply: `{"id":"from-spare","choices":[]}`}
	for _, x := range []struct {
		p provider.Provider
		f *fake
	}{
		{provider.Provider{ID: "plan", Name: "Plan", Key: "k", Models: []string{"m1"}}, plan},
		{provider.Provider{ID: "spare", Name: "Spare", Key: "k", Models: []string{"m2"}}, spare},
	} {
		up := httptest.NewServer(x.f)
		t.Cleanup(up.Close)
		x.p.Chat = up.URL + "/v1"
		if err := provider.Save(x.p); err != nil {
			t.Fatal(err)
		}
	}
	if err := provider.SaveGroup(provider.Group{ID: "hiddengrp", Name: "HiddenGrp", Members: []string{"spare/m2"}, Routing: provider.Ordered}); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	chatgptHits := 0
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		chatgptHits++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"output":"from chatgpt"}`)
	}))
	t.Cleanup(up.Close)
	was := provider.CodexBase
	provider.CodexBase = up.URL + "/backend-api/codex"
	t.Cleanup(func() { provider.CodexBase = was })

	apis := newSearchAPIs(t)
	if err := provider.SetSearchAPI(apis.api("tavily", "tvly-k")); err != nil {
		t.Fatal(err)
	}
	st := settings.Load()
	st.Searcher = "off"
	if err := settings.Save(st); err != nil {
		t.Fatal(err)
	}

	keys, secrets := newCaller(t, "Held")
	if _, err := access.Update("models-key", access.Change{Key: keys[0].ID, Models: []string{"plan/*"}}); err != nil {
		t.Fatal(err)
	}
	h := New().Front()

	// Forbidden models must return 403 and reach neither ChatGPT nor Tavily.
	for _, c := range []struct {
		path, model, mustNotLeak string
	}{
		{"/v1/alpha/search", "codex/gpt-5.5", ""},
		{"/alpha/search", "codex/gpt-5.5", ""},
		{CodexPath + "/alpha/search", "codex/gpt-5.5", ""},
		{CodexPath + "/alpha/search", "gpt-5.5", "codex/gpt-5.5"},
		{"/v1/alpha/search", "spare/m2", ""},
		{"/v1/alpha/search", "m2", "spare/m2"},
		{"/v1/alpha/search", "group/hiddengrp", "spare/m2"},
	} {
		w := frontPost(h, secrets[0], c.path, codexSearchBody(c.model))
		if w.Code != http.StatusForbidden {
			t.Errorf("%s model=%s: got %d %s, want 403", c.path, c.model, w.Code, w.Body.String())
		}
		if c.mustNotLeak != "" && strings.Contains(w.Body.String(), c.mustNotLeak) {
			t.Errorf("%s model=%s leaked %q: %s", c.path, c.model, c.mustNotLeak, w.Body.String())
		}
	}

	// An unknown model on a restricted key must return 404 (not 200 via
	// alphaSearchHere) and must not reveal disallowed providers/models.
	w := frontPost(h, secrets[0], "/v1/alpha/search", codexSearchBody("nonexistent/foo"))
	if w.Code != http.StatusNotFound {
		t.Errorf("unknown model on restricted key: got %d %s, want 404", w.Code, w.Body.String())
	}
	for _, leaked := range []string{"spare/m2", "codex/", "hiddengrp"} {
		if strings.Contains(w.Body.String(), leaked) {
			t.Errorf("unknown model 404 leaked %q: %s", leaked, w.Body.String())
		}
	}

	mu.Lock()
	hits := chatgptHits
	mu.Unlock()
	if hits != 0 || len(apis.asked) != 0 {
		t.Fatalf("refused searches reached upstreams: chatgpt=%d tavily=%v", hits, apis.asked)
	}

	// An allowed model still searches via magpie's web search.
	w = frontPost(h, secrets[0], "/v1/alpha/search", codexSearchBody("plan/m1"))
	got := readSearchReply(t, w)
	if !strings.Contains(got.Output, "go1.27.1") || len(apis.asked) != 1 {
		t.Fatalf("allowed model alpha search: %d %+v tavily=%v", w.Code, got, apis.asked)
	}
}

// Regression for #8012 (part 3): omitting "model" on /v1/images/generations,
// /v1/images/edits, and /v1/videos skipped Key.Models checks because draw.go
// and video.go gated enforcement behind named := model != "". A restricted
// gateway key could spend the owner's default image/video generator directly.
func TestRestrictedKeyOmittedModelImagesAndVideosRefusedWithoutLeak(t *testing.T) {
	s, e := easeled(t)
	t.Cleanup(s.imageStore.running.Wait)
	vidUp := newOpenAIVideos(t)
	saveFetched(t, provider.Provider{ID: "studio", Name: "Studio", Chat: vidUp.URL + "/v1", Key: "kA"})
	st := settings.Load()
	st.ImageGen = "art/gpt-image-1"
	st.VideoGen = "studio/vid-1"
	if err := settings.Save(st); err != nil {
		t.Fatal(err)
	}
	plan := &fake{t: t, ctype: "application/json", reply: `{"id":"from-plan","choices":[]}`}
	up := httptest.NewServer(plan)
	t.Cleanup(up.Close)
	if err := provider.Save(provider.Provider{ID: "plan", Name: "Plan", Key: "k", Chat: up.URL + "/v1", Models: []string{"m1"}}); err != nil {
		t.Fatal(err)
	}
	defDraw := Drawer()
	defVideo := Videomaker()
	if defDraw == "" || defVideo == "" {
		t.Fatalf("expected defaults, got drawer=%q video=%q", defDraw, defVideo)
	}

	keys, secrets := newCaller(t, "ChatOnly", "AllowedImg", "AllowedVid", "MCPOnly")
	for i, ms := range [][]string{
		{"plan/*"},
		{defDraw},
		{defVideo},
		{access.NoModels},
	} {
		if _, err := access.Update("models-key", access.Change{Key: keys[i].ID, Models: ms}); err != nil {
			t.Fatal(err)
		}
	}

	h := s.Front()
	b64PNG := base64.StdEncoding.EncodeToString(pngBytes)
	leaks := []string{defDraw, defVideo, "art/", "gpt-image-1", "studio/", "vid-1"}

	// Direct HTTP image/video calls omitting model must be refused 403 for
	// ChatOnly, reach zero upstreams, and reveal no default provider/model name.
	for _, c := range []struct{ path, body string }{
		{"/v1/images/generations", `{"prompt":"a cat"}`},
		{"/images/generations", `{"prompt":"a cat"}`},
		{"/v1/images/edits", `{"prompt":"a hat","image":"data:image/png;base64,` + b64PNG + `"}`},
		{"/images/edits", `{"prompt":"a hat","image":"data:image/png;base64,` + b64PNG + `"}`},
		{"/v1/videos", `{"prompt":"a kite"}`},
		{"/videos", `{"prompt":"a kite"}`},
	} {
		w := frontPost(h, secrets[0], c.path, c.body)
		if w.Code != http.StatusForbidden {
			t.Errorf("%s omitted model: got %d %s, want 403", c.path, w.Code, w.Body.String())
		}
		for _, secretName := range leaks {
			if strings.Contains(w.Body.String(), secretName) {
				t.Errorf("%s omitted model 403 leaked %q: %s", c.path, secretName, w.Body.String())
			}
		}
	}
	if n := len(e.got("/v1/images/generations")) + len(e.got("/v1/images/edits")); n != 0 {
		t.Fatalf("disallowed omitted-model image requests reached upstream %d times", n)
	}
	vidUp.mu.Lock()
	nVid := len(vidUp.bodies)
	vidUp.mu.Unlock()
	if nVid != 0 {
		t.Fatalf("disallowed omitted-model video requests reached upstream %d times", nVid)
	}

	// Keys explicitly allowed the default image/video model still work with model omitted.
	if w := frontPost(h, secrets[1], "/v1/images/generations", `{"prompt":"a cat"}`); w.Code != http.StatusOK {
		t.Fatalf("allowed key omitted image model: %d %s", w.Code, w.Body.String())
	}
	if w := frontPost(h, secrets[2], "/v1/videos", `{"prompt":"a kite"}`); w.Code != http.StatusOK {
		t.Fatalf("allowed key omitted video model: %d %s", w.Code, w.Body.String())
	}

	// MCP image server: tools/list must not leak disallowed default model names.
	const there = "192.0.2.9:5555"
	for _, secret := range []string{secrets[0], secrets[3]} {
		enum, desc := mcpModelProp(t, h, there, GenerateImageTool, "Authorization", "Bearer "+secret)
		if len(enum) != 0 {
			t.Errorf("image MCP enum leaked models: %v", enum)
		}
		for _, secretName := range []string{defDraw, "art/", "gpt-image-1"} {
			if strings.Contains(desc, secretName) {
				t.Errorf("image MCP description leaked %q: %s", secretName, desc)
			}
		}
	}
	// An MCP-only key with magpie-image allowed still works on the MCP server
	// with omitted model (documented in docs/reference.md).
	m := readImageReply(t, imagePost(h, there, imageToolCall(GenerateImageTool, map[string]any{"prompt": "a magpie"}), "Authorization", "Bearer "+secrets[3]))
	if m.Result.IsError {
		t.Fatalf("MCP-only key calling magpie-image with omitted model failed: %+v", m)
	}
}

// Regression for #8012 (sibling leak checks): GET /backend-api/codex/models
// and chat page ASR/TTS routes must neither bypass Key.Models nor reveal
// disallowed model names to a restricted gateway key.
func TestRestrictedKeySiblingRoutesLeakNoDisallowedModels(t *testing.T) {
	fresh(t)
	plan := &fake{t: t, ctype: "application/json", reply: `{"id":"from-plan","choices":[]}`}
	spare := &fake{t: t, ctype: "application/json", reply: `{"id":"from-spare","choices":[]}`}
	twoProviders(t, plan, spare)
	audioUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"text":"secret audio"}`)
	}))
	t.Cleanup(audioUp.Close)
	if err := provider.Save(provider.Provider{
		ID: "secretvoice", Name: "SecretVoice", Key: "k", Chat: audioUp.URL + "/v1",
		Models: []string{"whisper-1", "tts-1"},
	}); err != nil {
		t.Fatal(err)
	}
	keys, secrets := newCaller(t, "Held")
	if _, err := access.Update("models-key", access.Change{Key: keys[0].ID, Models: []string{"plan/*"}}); err != nil {
		t.Fatal(err)
	}
	h := New().Front()

	// GET /backend-api/codex/models with x-api-key + dummy Bearer must not
	// expose disallowed Magpie models.
	chatgpt(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"models":[{"slug":"gpt-5.5","display_name":"GPT 5.5"}]}`)
	})
	req := httptest.NewRequest(http.MethodGet, CodexPath+"/models", nil)
	req.RemoteAddr = "192.0.2.9:5555"
	req.Host = "127.0.0.1:3425"
	req.Header.Set("x-api-key", secrets[0])
	req.Header.Set("Authorization", "Bearer external-chatgpt-token")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code == http.StatusOK {
		for _, secretName := range []string{"spare/m2", "secretvoice/whisper-1", "secretvoice/tts-1"} {
			if strings.Contains(w.Body.String(), secretName) {
				t.Errorf("%s/models leaked disallowed model %q: %s", CodexPath, secretName, w.Body.String())
			}
		}
	}

	// Chat page TTS & ASR must return 403 and not leak secretvoice/* model ids.
	w = frontPost(h, secrets[0], ChatPagePath+"/v1/tools/tts", `{"text":"hello"}`)
	if w.Code != http.StatusForbidden {
		t.Errorf("chatTTS restricted key: got %d %s, want 403", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "secretvoice") || strings.Contains(w.Body.String(), "tts-1") {
		t.Errorf("chatTTS 403 leaked disallowed audio model: %s", w.Body.String())
	}

	var form bytes.Buffer
	mw := multipart.NewWriter(&form)
	part, _ := mw.CreateFormFile("file", "a.wav")
	part.Write([]byte("RIFF0000WAVE"))
	mw.Close()
	r := httptest.NewRequest(http.MethodPost, ChatPagePath+"/v1/tools/asr", bytes.NewReader(form.Bytes()))
	r.RemoteAddr = "192.0.2.9:5555"
	r.Host = "127.0.0.1:3425"
	r.Header.Set("Authorization", "Bearer "+secrets[0])
	r.Header.Set("Content-Type", mw.FormDataContentType())
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusForbidden {
		t.Errorf("chatASR restricted key: got %d %s, want 403", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "secretvoice") || strings.Contains(w.Body.String(), "whisper-1") {
		t.Errorf("chatASR 403 leaked disallowed audio model: %s", w.Body.String())
	}

	// Missing settings.ImageGen must not leak its disallowed model name to a restricted key.
	st := settings.Load()
	st.ImageGen = "gonevendor/secret-drawer"
	if err := settings.Save(st); err != nil {
		t.Fatal(err)
	}
	w = frontPost(h, secrets[0], "/v1/images/generations", `{"prompt":"a cat"}`)
	if w.Code != http.StatusBadRequest && w.Code != http.StatusForbidden {
		t.Errorf("missing drawer with restricted key: got %d %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "gonevendor/secret-drawer") {
		t.Errorf("missing drawer leaked disallowed Settings.ImageGen: %s", w.Body.String())
	}
}

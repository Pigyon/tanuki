package tanuki

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// The fixtures in testdata mirror the shape of a current Claude Code request
// and streamed response: cached system blocks, tool schemas with "$schema",
// signed thinking, tool_use and tool_result blocks, an image, metadata. The
// values are invented. Unit tests built from hand-written bodies missed that
// rewriting "$schema" broke every request, so these run the proxy over what
// Claude Code actually sends.

// fixtureRealValues are the targets the request fixture names.
var fixtureRealValues = []string{
	"acme-corp.com", "bounty.acme-corp.com", "portal.acme-corp.com",
	"sso.acme-corp.com", "security@acme-corp.com", "52.94.236.248",
}

func readFixture(tb testing.TB, name string) []byte {
	tb.Helper()

	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		tb.Fatalf("reading fixture: %v", err)
	}

	return data
}

// assertPreserved walks the original and anonymized documents together and
// fails on any protocol, signed or binary value that changed. Prose may change;
// nothing else may.
func assertPreserved(t *testing.T, path string, orig, out any) {
	t.Helper()

	switch o := orig.(type) {
	case map[string]any:
		assertObjectPreserved(t, path, o, out)
	case []any:
		got, ok := out.([]any)
		if !ok || len(got) != len(o) {
			t.Errorf("%s: array shape changed", path)
			return
		}

		for i := range o {
			assertPreserved(t, path, o[i], got[i])
		}
	case string:
		if _, ok := out.(string); !ok {
			t.Errorf("%s: string became %T", path, out)
		}
	default:
		if !reflect.DeepEqual(orig, out) {
			t.Errorf("%s changed: %v -> %v", path, orig, out)
		}
	}
}

func assertObjectPreserved(t *testing.T, path string, orig map[string]any, out any) {
	t.Helper()

	got, ok := out.(map[string]any)
	if !ok || len(got) != len(orig) {
		t.Errorf("%s: object shape changed", path)
		return
	}

	for k, v := range orig {
		if keepAsIs(orig, k) || opaqueKeys[k] {
			if !reflect.DeepEqual(v, got[k]) {
				t.Errorf("%s.%s changed: %v -> %v", path, k, v, got[k])
			}

			continue
		}

		assertPreserved(t, path+"."+k, v, got[k])
	}
}

// TestClaudeCodeRequest runs a Claude Code request through anonymization on a
// fresh engagement, as the first request of a session does.
func TestClaudeCodeRequest(t *testing.T) {
	engDir := proxyEngagement(t)
	body := readFixture(t, "claude_code_request.json")

	out, err := anonymizeUpstreamBody(body)
	if err != nil {
		t.Fatalf("anonymizeUpstreamBody: %v", err)
	}

	var orig, got any
	if err := json.Unmarshal(body, &orig); err != nil {
		t.Fatal(err)
	}

	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("anonymized body is not JSON: %v", err)
	}

	assertPreserved(t, "$", orig, got)

	lower := strings.ToLower(string(out))
	for _, realValue := range fixtureRealValues {
		if strings.Contains(lower, realValue) {
			t.Errorf("real value %q reached the upstream body", realValue)
		}
	}

	for _, d := range []string{"claude.com", "json-schema.org"} {
		if mappingExists(engDir, "domain", d) {
			t.Errorf("%s was mapped as a target", d)
		}
	}

	// Claude Code resends the whole conversation every turn. The same history
	// must anonymize to the same bytes, or prompt caching misses every time.
	again, err := anonymizeUpstreamBody(body)
	if err != nil {
		t.Fatalf("second anonymizeUpstreamBody: %v", err)
	}

	if string(again) != string(out) {
		t.Error("the same request anonymized differently the second time")
	}
}

// TestPreserveSystemCache covers the opt-in cache-preserving mode: system and
// tools reach the API byte-identical so the provider can serve them from cache,
// while the live targets in messages are still rewritten and gated.
func TestPreserveSystemCache(t *testing.T) {
	t.Setenv("TANUKI_PRESERVE_SYSTEM_CACHE", "1")

	proxyEngagement(t)

	body := readFixture(t, "claude_code_request.json")

	out, err := anonymizeUpstreamBody(body)
	if err != nil {
		t.Fatalf("anonymizeUpstreamBody: %v", err)
	}

	var orig, got map[string]json.RawMessage
	if err := json.Unmarshal(body, &orig); err != nil {
		t.Fatal(err)
	}

	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("anonymized body is not JSON: %v", err)
	}

	// Compared as bytes: a reordered key is equal as a map and still a miss.
	for _, key := range []string{"system", "tools"} {
		var want bytes.Buffer
		if err := json.Compact(&want, orig[key]); err != nil {
			t.Fatal(err)
		}

		if !bytes.Equal(got[key], want.Bytes()) {
			t.Errorf("%s changed; the provider prompt cache will miss", key)
		}
	}

	lower := strings.ToLower(string(got["messages"]))

	for _, realValue := range fixtureRealValues {
		if strings.Contains(lower, realValue) {
			t.Errorf("real value %q reached the messages", realValue)
		}
	}
}

// sseClient replays a stream as Claude Code assembles it: the concatenated
// text of each content block, keyed by block index, plus every thinking and
// signature delta exactly as it arrived.
type sseClient struct {
	blocks map[float64]string
	signed []string
}

func readSSE(t *testing.T, stream string) sseClient {
	t.Helper()

	client := sseClient{blocks: map[float64]string{}}

	for line := range strings.Lines(stream) {
		payload, ok := strings.CutPrefix(strings.TrimRight(line, "\r\n"), "data: ")
		if !ok {
			continue
		}

		var ev struct {
			Type  string         `json:"type"`
			Index float64        `json:"index"`
			Delta map[string]any `json:"delta"`
		}

		if err := json.Unmarshal([]byte(payload), &ev); err != nil {
			t.Fatalf("event is not JSON: %q", payload)
		}

		if ev.Type != "content_block_delta" {
			continue
		}

		text, _ := ev.Delta["text"].(string)
		partial, _ := ev.Delta["partial_json"].(string)

		switch ev.Delta["type"] {
		case "text_delta", "input_json_delta":
			client.blocks[ev.Index] += text + partial
		default:
			client.signed = append(client.signed, payload)
		}
	}

	return client
}

// TestClaudeCodeResponse streams a Claude Code response back through the
// proxy's SSE path.
// reverseRewriters builds the pair streamSSEWithRewrite takes: one for prose,
// one for text inside a JSON fragment.
func reverseRewriters(engDir string) (rw, rwJSON *rewriter) {
	mappings := loadMappings(engDir)

	return newRewriter(mappings, directionF2R),
		newRewriterEscaping(mappings, directionF2R, jsonStringInterior)
}

func TestClaudeCodeResponse(t *testing.T) {
	engDir := proxyEngagement(t, "acme-corp.com", "sso.acme-corp.com")
	stream := string(readFixture(t, "claude_code_response.sse"))

	rec := httptest.NewRecorder()
	rw, rwJSON := reverseRewriters(engDir)
	streamSSEWithRewrite(rec, strings.NewReader(stream), rw, rwJSON)

	sent, got := readSSE(t, stream), readSSE(t, rec.Body.String())

	// Thinking is signed: every thinking and signature delta arrives as sent.
	if !reflect.DeepEqual(got.signed, sent.signed) {
		t.Errorf("thinking or signature deltas changed:\n got %q\nwant %q", got.signed, sent.signed)
	}

	// Fiction values arrive split across deltas ("local", "host:90", "02")
	// and must still be reversed once the client joins them.
	wantText := "The login on acme-corp.com redirects to the acme-corp SSO at sso.acme-corp.com. Next I'll fetch it."
	if got.blocks[1] != wantText {
		t.Errorf("text block:\n got %q\nwant %q", got.blocks[1], wantText)
	}

	wantInput := `{"command": "curl -sI https://acme-corp.com/admin"}`
	if got.blocks[2] != wantInput {
		t.Errorf("tool input:\n got %q\nwant %q", got.blocks[2], wantInput)
	}

	if !strings.HasSuffix(rec.Body.String(), "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n") {
		t.Error("stream did not end with message_stop")
	}
}

// TestStreamReleasesHeldTextAtEnd: a stream cut off before its block ends
// must still deliver the tail it was holding back, reversed.
func TestStreamReleasesHeldTextAtEnd(t *testing.T) {
	engDir := proxyEngagement(t, testBaseDomain)

	delta := func(text string) string {
		return `data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"` + text + `"}}` + "\n\n"
	}

	rec := httptest.NewRecorder()
	rw, rwJSON := reverseRewriters(engDir)
	streamSSEWithRewrite(rec, strings.NewReader(delta("see local")+delta("host:9000")), rw, rwJSON)

	if got := readSSE(t, rec.Body.String()).blocks[0]; got != "see "+testBaseDomain {
		t.Errorf("text = %q, want %q", got, "see "+testBaseDomain)
	}
}

// TestSplitHeldKeepsOnlyPossibleFiction: text is held back only while its tail
// could still become a fiction value, so ordinary text streams through.
func TestSplitHeldKeepsOnlyPossibleFiction(t *testing.T) {
	engDir := proxyEngagement(t, testBaseDomain)
	rw := newRewriter(loadMappings(engDir), directionF2R)

	for _, tc := range []struct{ in, send, hold string }{
		{"plain text, nothing to see!", "plain text, nothing to see!", ""},
		// One letter that starts a fiction waits for the next delta too.
		{"the end", "the en", "d"},
		{"reached local", "reached ", "local"},
		{"reached LOCALHOST:90", "reached ", "LOCALHOST:90"},
		{"reached localhost:9000", "reached ", "localhost:9000"},
		{"the DEVTARGET", "the ", "DEVTARGET"},
	} {
		if send, hold := rw.splitHeld(tc.in); send != tc.send || hold != tc.hold {
			t.Errorf("splitHeld(%q) = %q, %q; want %q, %q", tc.in, send, hold, tc.send, tc.hold)
		}
	}
}

// BenchmarkAnonymizeNextTurn measures a request whose history was already seen
// in the previous one, which is every request after the first: Claude Code
// resends the whole conversation each turn.
func BenchmarkAnonymizeNextTurn(b *testing.B) {
	b.Setenv("TANUKI_DATA", b.TempDir())
	initLogger()
	proxyCache.invalidate()

	engDir := engagementDir("bench")
	if err := seedEngagement(engDir, defaultFictionOrg); err != nil {
		b.Fatal(err)
	}

	if err := writeFileContent(filepath.Join(dataDir(), "current_engagement"), "bench"); err != nil {
		b.Fatal(err)
	}

	var req map[string]any
	if err := json.Unmarshal(readFixture(b, "claude_code_request.json"), &req); err != nil {
		b.Fatal(err)
	}

	// About 1 MB of tool output, the size of a long session's history.
	output := strings.Repeat("GET /api/v2/orders?page=3 HTTP/1.1 200 OK from bounty.acme-corp.com in 12ms\n", 160)
	messages, _ := req["messages"].([]any)

	for i := range 80 {
		messages = append(messages,
			map[string]any{"role": "assistant", "content": fmt.Sprintf("Checked page %d.", i)},
			map[string]any{"role": "user", "content": output + fmt.Sprintf("turn %d", i)})
	}

	req["messages"] = messages

	body, err := json.Marshal(req)
	if err != nil {
		b.Fatal(err)
	}

	if _, err := anonymizeUpstreamBody(body); err != nil {
		b.Fatal(err)
	}

	b.SetBytes(int64(len(body)))

	for b.Loop() {
		if _, err := anonymizeUpstreamBody(body); err != nil {
			b.Fatal(err)
		}
	}
}

// TestToolInputDeltaStaysValidJSON: input_json_delta carries a slice of the
// tool's argument JSON. A real value holding a quote or a backslash was
// inserted raw, so the arguments Claude Code accumulated no longer parsed and
// the tool call was lost.
func TestToolInputDeltaStaysValidJSON(t *testing.T) {
	engDir := proxyEngagement(t)

	const realPath = `C:\logs\"run one".txt`

	if _, err := addCustomRule(engDir, realPath, "REPORTFILE"); err != nil {
		t.Fatalf("addCustomRule: %v", err)
	}

	fragment := `{\"file_path\": \"REPORTFILE\"}`
	event := `data: {"type":"content_block_delta","index":0,` +
		`"delta":{"type":"input_json_delta","partial_json":"` + fragment + `"}}` + "\n\n"

	rec := httptest.NewRecorder()
	rw, rwJSON := reverseRewriters(engDir)
	streamSSEWithRewrite(rec, strings.NewReader(event), rw, rwJSON)

	got := readSSE(t, rec.Body.String()).blocks[0]

	var args map[string]string
	if err := json.Unmarshal([]byte(got), &args); err != nil {
		t.Fatalf("accumulated tool input does not parse: %v\n  %s", err, got)
	}

	if args["file_path"] != realPath {
		t.Errorf("file_path = %q, want %q", args["file_path"], realPath)
	}
}

// TestPrefilledBlockTextIsReversed: a block can open with text already in it,
// and only the deltas after it were held back, so a fiction value straddling
// the two was never reassembled and the operator read the fiction.
func TestPrefilledBlockTextIsReversed(t *testing.T) {
	engDir := proxyEngagement(t, testBaseDomain)

	stream := "event: content_block_start\n" +
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":"connect to local"}}` + "\n\n" +
		"event: content_block_delta\n" +
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"host:9000 now"}}` + "\n\n" +
		"event: content_block_stop\n" + `data: {"type":"content_block_stop","index":0}` + "\n\n"

	rec := httptest.NewRecorder()
	rw, rwJSON := reverseRewriters(engDir)
	streamSSEWithRewrite(rec, strings.NewReader(stream), rw, rwJSON)

	// The client joins the block's own text with the deltas that follow, so
	// the settled part stays in the start event and the value completes in the
	// delta; readSSE only accumulates deltas, so check both directly.
	out := rec.Body.String()
	if !strings.Contains(out, `"text":"connect to "`) {
		t.Errorf("start event did not keep the settled text: %s", out)
	}

	if got := readSSE(t, out).blocks[0]; got != testBaseDomain+" now" {
		t.Errorf("delta text = %q, want the reversed target", got)
	}

	if strings.Contains(out, testFictionBase) {
		t.Errorf("fiction survived in the stream: %s", out)
	}
}

package gemini

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/relay/channel/openai"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
)

// Upstream Gemini SSE events. The first six were captured on the wire on 2026-12-09 (what the
// upstream returned for a one-tool request); sseTwoCallsAndStop is a synthetic parallel-call variant.
const sseEmpty = `{"candidates": [{"content": {"role": "model", "parts": [{"text": ""}]}, "index": 0}]}`
const sseEmpty2 = `{"candidates": [{"content": {"parts": [{"text": ""}], "role": "model"}, "index": 0}], "modelVersion": "gemini-4-carbon", "responseId": "1fe4535dda20d97a"}`
const sseThought = `{"candidates": [{"content": {"parts": [{"text": "Simulating weather tool calls for Beijing", "thought": true}], "role": "model"}, "index": 0}], "modelVersion": "gemini-4-carbon", "responseId": "1fe4535dda20d97a"}`
const sseCallAndStop = `{"candidates": [{"content": {"parts": [{"functionCall": {"args": {"city": "Beijing"}, "id": "call_ed99c1ca", "name": "get_weather"}}], "role": "model"}, "finishReason": "STOP", "index": 0}], "usageMetadata": {"candidatesTokenCount": 33, "promptTokenCount": 450, "thoughtsTokenCount": 7, "totalTokenCount": 490}}`
const sseCallOnly = `{"candidates": [{"content": {"parts": [{"functionCall": {"args": {"city": "Beijing"}, "id": "call_ed99c1ca", "name": "get_weather"}}], "role": "model"}, "index": 0}], "modelVersion": "gemini-4-carbon", "responseId": "1fe4535dda20d97a"}`
const sseStopAndUsage = `{"candidates": [{"content": {"parts": [{"text": ""}], "role": "model"}, "finishReason": "STOP", "index": 0}], "usageMetadata": {"candidatesTokenCount": 33, "promptTokenCount": 450, "thoughtsTokenCount": 7, "totalTokenCount": 490}}`
const sseTwoCallsAndStop = `{"candidates": [{"content": {"parts": [{"functionCall": {"args": {"city": "Beijing"}, "id": "call_1", "name": "get_weather"}}, {"functionCall": {"args": {"q": "wind"}, "id": "call_2", "name": "search"}}], "role": "model"}, "finishReason": "STOP", "index": 0}], "usageMetadata": {"candidatesTokenCount": 33, "promptTokenCount": 450, "thoughtsTokenCount": 7, "totalTokenCount": 490}}`

var streamShapeCases = []struct {
	name    string
	events  []string
	argList []string
}{
	{"thought then call+STOP", []string{sseEmpty, sseEmpty2, sseThought, sseCallAndStop}, []string{`{\"city\":\"Beijing\"}`}},
	{"call first", []string{sseEmpty, sseCallAndStop}, []string{`{\"city\":\"Beijing\"}`}},
	{"parallel calls first", []string{sseEmpty, sseTwoCallsAndStop}, []string{`{\"city\":\"Beijing\"}`, `{\"q\":\"wind\"}`}},
	{"call then STOP event", []string{sseEmpty, sseThought, sseCallOnly, sseStopAndUsage}, []string{`{\"city\":\"Beijing\"}`}},
}

// A Gemini channel must emit tool calls the way OpenAI does: in their own chunk, followed by one
// chunk carrying finish_reason. A tool call that shares its chunk with finish_reason is dropped
// by StreamResponseOpenAI2Claude, which defers closing on such chunks until usage arrives.
func TestGeminiStreamToolCallShape(t *testing.T) {
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 300 // set by config in production; zero would panic time.NewTicker
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })
	gin.SetMode(gin.TestMode)

	for _, c := range streamShapeCases {
		t.Run(c.name, func(t *testing.T) {
			openAIStream := geminiStream(t, types.RelayFormatOpenAI, c.events)

			named, finishes, hasUsage := 0, []string{}, false
			for _, chunk := range dataLines(openAIStream) {
				if chunk == "[DONE]" {
					continue
				}
				var resp dto.ChatCompletionsStreamResponse
				if err := common.Unmarshal([]byte(chunk), &resp); err != nil {
					t.Fatalf("bad chunk %s", chunk)
				}
				if len(resp.Choices) == 0 {
					hasUsage = resp.Usage != nil && resp.Usage.CompletionTokens > 0
					continue
				}
				choice := resp.Choices[0]
				for _, call := range choice.Delta.ToolCalls {
					if call.Function.Name != "" {
						named++
					}
					if choice.FinishReason != nil {
						t.Fatalf("tool call shares its chunk with finish_reason=%s\nstream: %s", *choice.FinishReason, summarizeOpenAI(openAIStream))
					}
				}
				if choice.FinishReason != nil {
					finishes = append(finishes, *choice.FinishReason)
				}
			}
			if named != len(c.argList) {
				t.Fatalf("%d tool calls carry a name, want %d\nstream: %s", named, len(c.argList), summarizeOpenAI(openAIStream))
			}
			if len(finishes) != 1 || finishes[0] != "tool_calls" || !hasUsage {
				t.Fatalf("finish_reason sequence %v, usage chunk %v; want exactly [tool_calls] then usage\nstream: %s", finishes, hasUsage, summarizeOpenAI(openAIStream))
			}

			// A downstream relay with an OpenAI-type channel serving a Claude-format client.
			assertClaudeToolCalls(t, downstreamClaudeStream(t, openAIStream), c.argList)
			// A Claude-format client talking to this relay directly.
			assertClaudeToolCalls(t, geminiStream(t, types.RelayFormatClaude, c.events), c.argList)
		})
	}
}

func geminiStream(t *testing.T, format types.RelayFormat, events []string) string {
	t.Helper()
	body := ""
	for _, e := range events {
		body += "data: " + e + "\r\n\r\n"
	}
	info, w, c := newStreamHop(format)
	if _, apiErr := GeminiChatStreamHandler(c, info, sseResponse(body)); apiErr != nil {
		t.Fatalf("GeminiChatStreamHandler error: %v", apiErr)
	}
	return w.Body.String()
}

// downstreamClaudeStream replays an OpenAI-format stream the way a downstream new-api with an
// OpenAI-type channel hands it to a Claude-format client.
func downstreamClaudeStream(t *testing.T, openAIStream string) string {
	t.Helper()
	info, w, c := newStreamHop(types.RelayFormatClaude)
	if _, apiErr := openai.OaiStreamHandler(c, info, sseResponse(openAIStream)); apiErr != nil {
		t.Fatalf("OaiStreamHandler error: %v", apiErr)
	}
	return w.Body.String()
}

func newStreamHop(format types.RelayFormat) (*relaycommon.RelayInfo, *httptest.ResponseRecorder, *gin.Context) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	info := &relaycommon.RelayInfo{
		RelayFormat:        format,
		OriginModelName:    "gemini-4-carbon",
		ShouldIncludeUsage: true,
		ChannelMeta:        &relaycommon.ChannelMeta{UpstreamModelName: "gemini-4-carbon"},
	}
	info.ClaudeConvertInfo = &relaycommon.ClaudeConvertInfo{LastMessagesType: relaycommon.LastMessageTypeNone} // as GenRelayInfo does
	return info, w, c
}

func sseResponse(body string) *http.Response {
	return &http.Response{Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Content-Type": []string{"text/event-stream"}}}
}

func dataLines(out string) []string {
	var lines []string
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "data: ") {
			lines = append(lines, strings.TrimPrefix(line, "data: "))
		}
	}
	return lines
}

func assertClaudeToolCalls(t *testing.T, out string, argList []string) {
	t.Helper()
	if got := strings.Count(out, `"content_block":{"type":"tool_use"`); got != len(argList) {
		t.Fatalf("%d tool_use blocks, want %d\nstream: %s", got, len(argList), summarizeClaude(out))
	}
	for _, want := range argList {
		if !strings.Contains(out, `"partial_json":"`+want+`"`) {
			t.Fatalf("missing tool arguments %s\nstream: %s", want, summarizeClaude(out))
		}
	}
	if !strings.Contains(out, `"stop_reason":"tool_use"`) || !strings.Contains(out, "message_stop") {
		t.Fatalf("stream does not end with stop_reason=tool_use + message_stop\nstream: %s", summarizeClaude(out))
	}
	next := 0
	for _, line := range dataLines(out) {
		var resp dto.ClaudeResponse
		if err := common.Unmarshal([]byte(line), &resp); err != nil || resp.Type != "content_block_start" {
			continue
		}
		if resp.Index == nil || *resp.Index != next {
			t.Fatalf("content_block_start index %v, want %d\nstream: %s", resp.Index, next, summarizeClaude(out))
		}
		next++
	}
}

// summarizeOpenAI and summarizeClaude render a stream on one line for failure messages.
func summarizeOpenAI(out string) string {
	var sb strings.Builder
	for _, line := range dataLines(out) {
		if line == "[DONE]" {
			sb.WriteString("[DONE] ")
			continue
		}
		var resp dto.ChatCompletionsStreamResponse
		if err := common.Unmarshal([]byte(line), &resp); err != nil {
			sb.WriteString("BAD-JSON ")
			continue
		}
		if len(resp.Choices) == 0 {
			fmt.Fprintf(&sb, "usage(p=%d,c=%d) ", resp.Usage.PromptTokens, resp.Usage.CompletionTokens)
			continue
		}
		choice := resp.Choices[0]
		kind := "empty"
		switch {
		case choice.Delta.GetReasoningContent() != "":
			kind = "reasoning"
		case choice.Delta.GetContentString() != "":
			kind = "text"
		case choice.Delta.Role != "":
			kind = "role"
		}
		finish := "-"
		if choice.FinishReason != nil {
			finish = *choice.FinishReason
		}
		fmt.Fprintf(&sb, "{%s fr=%s", kind, finish)
		for _, call := range choice.Delta.ToolCalls {
			fmt.Fprintf(&sb, " tool(%s %s)", call.Function.Name, call.Function.Arguments)
		}
		sb.WriteString("} ")
	}
	return sb.String()
}

func summarizeClaude(out string) string {
	var got []string
	for _, line := range dataLines(out) {
		var resp dto.ClaudeResponse
		if err := common.Unmarshal([]byte(line), &resp); err != nil {
			got = append(got, "BAD-JSON")
			continue
		}
		index := ""
		if resp.Index != nil {
			index = fmt.Sprint(*resp.Index)
		}
		switch resp.Type {
		case "content_block_start":
			name := ""
			if resp.ContentBlock != nil {
				name = resp.ContentBlock.Type
				if resp.ContentBlock.Name != "" {
					name += ":" + resp.ContentBlock.Name
				}
			}
			got = append(got, "start"+index+"("+name+")")
		case "content_block_delta":
			if resp.Delta != nil && resp.Delta.Type == "input_json_delta" && resp.Delta.PartialJson != nil {
				got = append(got, "json("+*resp.Delta.PartialJson+")")
			}
		case "message_delta":
			stop := ""
			if resp.Delta != nil && resp.Delta.StopReason != nil {
				stop = *resp.Delta.StopReason
			}
			got = append(got, "message_delta(stop="+stop+")")
		default:
			got = append(got, resp.Type)
		}
	}
	return strings.Join(got, " ")
}

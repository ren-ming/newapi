package service

import (
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/stretchr/testify/require"
)

func TestBuildClaudeUsageFromOpenAIUsage(t *testing.T) {
	require.Nil(t, buildClaudeUsageFromOpenAIUsage(nil))

	tests := []struct {
		name         string
		prompt       int
		read         int
		creation     int
		creation5m   int
		creation1h   int
		semantic     string
		wantInput    int
		wantCreation int
		wantTotal    int
	}{
		{name: "without cache", prompt: 100, wantInput: 100, wantTotal: 100},
		{name: "opus cache write", prompt: 129815, creation: 114545, wantInput: 15270, wantCreation: 114545, wantTotal: 129815},
		{name: "opus mixed cache", prompt: 130012, read: 85909, creation: 28636, semantic: "openai", wantInput: 15467, wantCreation: 28636, wantTotal: 130012},
		{name: "gpt cache read", prompt: 49337, read: 49152, wantInput: 185, wantTotal: 49337},
		{name: "fully cached", prompt: 49152, read: 49152, wantInput: 0, wantTotal: 49152},
		{name: "split creation only", prompt: 1000, read: 100, creation5m: 200, creation1h: 300, wantInput: 400, wantCreation: 500, wantTotal: 1000},
		{name: "aggregate includes split", prompt: 1000, read: 100, creation: 500, creation5m: 200, creation1h: 300, wantInput: 400, wantCreation: 500, wantTotal: 1000},
		{name: "anthropic input already excludes cache", prompt: 15467, read: 85909, creation: 28636, semantic: "anthropic", wantInput: 15467, wantCreation: 28636, wantTotal: 130012},
		{name: "inconsistent upstream counts cannot produce negative input", prompt: 10, read: 20, wantInput: 0, wantTotal: 20},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			upstream := &dto.Usage{
				PromptTokens: tt.prompt, CompletionTokens: 45,
				TotalTokens: tt.prompt + 45, UsageSemantic: tt.semantic,
				PromptTokensDetails: dto.InputTokenDetails{
					CachedTokens: tt.read, CachedCreationTokens: tt.creation,
				},
				ClaudeCacheCreation5mTokens: tt.creation5m,
				ClaudeCacheCreation1hTokens: tt.creation1h,
			}
			before := *upstream
			got := buildClaudeUsageFromOpenAIUsage(upstream)
			require.Equal(t, tt.wantInput, got.InputTokens)
			require.Equal(t, tt.read, got.CacheReadInputTokens)
			require.Equal(t, tt.wantCreation, got.CacheCreationInputTokens)
			require.Equal(t, tt.wantTotal, got.InputTokens+got.CacheReadInputTokens+got.GetCacheCreationTotalTokens())
			require.Equal(t, 45, got.OutputTokens)
			if tt.wantCreation > 0 {
				require.NotNil(t, got.CacheCreation)
				require.Equal(t, tt.wantCreation, got.GetCacheCreation5mTokens()+got.GetCacheCreation1hTokens())
			} else {
				require.Nil(t, got.CacheCreation)
			}
			require.Equal(t, before, *upstream, "conversion must preserve upstream billing usage")
		})
	}
}

func TestOpenAIToClaudeResponsesDoNotDoubleCountCache(t *testing.T) {
	upstream := dto.Usage{
		PromptTokens: 130012, CompletionTokens: 45, TotalTokens: 130057,
		PromptTokensDetails: dto.InputTokenDetails{CachedTokens: 85909, CachedCreationTokens: 28636},
	}
	checkUsage := func(t *testing.T, usage *dto.ClaudeUsage) {
		t.Helper()
		require.NotNil(t, usage)
		// Verify the serialized usage that an Anthropic client will add together.
		data, err := common.Marshal(usage)
		require.NoError(t, err)
		var decoded dto.ClaudeUsage
		require.NoError(t, common.Unmarshal(data, &decoded))
		require.Equal(t, 15467, decoded.InputTokens)
		require.Equal(t, 85909, decoded.CacheReadInputTokens)
		require.Equal(t, 28636, decoded.CacheCreationInputTokens)
		require.Equal(t, 130012, decoded.InputTokens+decoded.CacheReadInputTokens+decoded.CacheCreationInputTokens)
		require.Equal(t, 45, decoded.OutputTokens)
	}

	t.Run("nonstream response", func(t *testing.T) {
		response := ResponseOpenAI2Claude(&dto.OpenAITextResponse{Usage: upstream}, &relaycommon.RelayInfo{})
		checkUsage(t, response.Usage)
	})
	for _, cachedUsage := range []bool{false, true} {
		name := "stream usage chunk"
		if cachedUsage {
			name = "stream stored usage"
		}
		t.Run(name, func(t *testing.T) {
			info := &relaycommon.RelayInfo{
				SendResponseCount: 2,
				ClaudeConvertInfo: &relaycommon.ClaudeConvertInfo{LastMessagesType: relaycommon.LastMessageTypeNone},
			}
			chunk := &dto.ChatCompletionsStreamResponse{Usage: &upstream}
			if cachedUsage {
				info.ClaudeConvertInfo.Usage = &upstream
				chunk.Usage = nil
			}
			events := StreamResponseOpenAI2Claude(chunk, info)
			require.Len(t, events, 2)
			require.Equal(t, "message_delta", events[0].Type)
			checkUsage(t, events[0].Usage)
			require.Equal(t, "message_stop", events[1].Type)
		})
	}
}

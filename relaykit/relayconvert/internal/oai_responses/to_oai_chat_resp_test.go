package oairesponses

import (
	"testing"

	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResponsesResponseToChatCompletionsPreservesTextAndToolCalls(t *testing.T) {
	resp := &dto.OpenAIResponsesResponse{
		ID:        "resp_1",
		CreatedAt: 123,
		Model:     "gpt-test",
		Status:    []byte(`"completed"`),
		Output: []dto.ResponsesOutput{
			{
				Type: responsesOutputTypeMessage,
				Role: "assistant",
				Content: []dto.ResponsesOutputContent{
					{Type: "output_text", Text: "I will call a tool."},
				},
			},
			{
				Type:      responsesOutputTypeFunctionCall,
				ID:        "fc_1",
				CallId:    "call_1",
				Name:      "lookup",
				Arguments: []byte(`{"q":"x"}`),
			},
		},
		Usage: &dto.Usage{InputTokens: 3, OutputTokens: 4, TotalTokens: 7},
	}

	chat, usage, err := ResponsesResponseToChatCompletionsResponse(resp, "chatcmpl_1")
	require.NoError(t, err)
	require.NotNil(t, usage)

	require.Len(t, chat.Choices, 1)
	assert.Equal(t, "tool_calls", chat.Choices[0].FinishReason)
	assert.Equal(t, "I will call a tool.", chat.Choices[0].Message.StringContent())
	toolCalls := chat.Choices[0].Message.ParseToolCalls()
	require.Len(t, toolCalls, 1)
	assert.Equal(t, "call_1", toolCalls[0].ID)
	assert.Equal(t, "lookup", toolCalls[0].Function.Name)
	assert.Equal(t, `{"q":"x"}`, toolCalls[0].Function.Arguments)
	assert.Equal(t, 7, usage.TotalTokens)
}

func TestResponsesResponseToChatCompletionsPreservesReasoningSummary(t *testing.T) {
	resp := &dto.OpenAIResponsesResponse{
		ID:     "resp_1",
		Model:  "gpt-test",
		Status: []byte(`"completed"`),
		Output: []dto.ResponsesOutput{
			{
				Type: responsesOutputTypeReasoning,
				Content: []dto.ResponsesOutputContent{
					{Type: "summary_text", Text: "first summary"},
					{Type: "summary_text", Text: "\n\nsecond summary"},
				},
			},
			{
				Type: responsesOutputTypeMessage,
				Role: "assistant",
				Content: []dto.ResponsesOutputContent{
					{Type: "output_text", Text: "final"},
				},
			},
		},
	}

	chat, _, err := ResponsesResponseToChatCompletionsResponse(resp, "chatcmpl_1")
	require.NoError(t, err)
	assert.Equal(t, "first summary\n\nsecond summary", chat.Choices[0].Message.GetReasoningContent())
	assert.Equal(t, "final", chat.Choices[0].Message.StringContent())
}

func TestResponsesFinishReasonFromIncompleteStatus(t *testing.T) {
	tests := []struct {
		name   string
		reason string
		want   string
	}{
		{name: "max output", reason: responsesIncompleteReasonMaxTokens, want: "length"},
		{name: "content filter", reason: responsesIncompleteReasonContentFilter, want: "content_filter"},
		{name: "unknown", reason: "other", want: "length"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := ResponsesFinishReasonFromStatus(&dto.OpenAIResponsesResponse{
				Status:            []byte(`"incomplete"`),
				IncompleteDetails: &dto.IncompleteDetails{Reason: tt.reason},
			})
			require.True(t, ok)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestResponsesStreamEventToChatChunksUsesOutputIndexForToolArguments(t *testing.T) {
	state := newTestResponsesStreamState()
	outputIndex := 1

	var chunks []dto.ChatCompletionsStreamResponse
	chunks = append(chunks, mustStreamChunks(t, state, &dto.ResponsesStreamResponse{Type: responsesEventCreated})...)
	chunks = append(chunks, mustStreamChunks(t, state, &dto.ResponsesStreamResponse{Type: responsesEventOutputTextDelta, Delta: "text before tool"})...)
	chunks = append(chunks, mustStreamChunks(t, state, &dto.ResponsesStreamResponse{
		Type:        responsesEventFunctionArgsDelta,
		OutputIndex: &outputIndex,
		Delta:       `{"cmd":"ls"}`,
	})...)
	chunks = append(chunks, mustStreamChunks(t, state, &dto.ResponsesStreamResponse{
		Type:        responsesEventOutputItemAdded,
		OutputIndex: &outputIndex,
		Item: &dto.ResponsesOutput{
			Type:   responsesOutputTypeFunctionCall,
			ID:     "fc_1",
			CallId: "call_1",
			Name:   "exec",
		},
	})...)
	chunks = append(chunks, mustStreamChunks(t, state, &dto.ResponsesStreamResponse{
		Type: responsesEventCompleted,
		Response: &dto.OpenAIResponsesResponse{
			Status: []byte(`"completed"`),
			Usage:  &dto.Usage{InputTokens: 1, OutputTokens: 2, TotalTokens: 3},
		},
	})...)

	require.Len(t, chunks, 4)
	assert.Equal(t, "assistant", chunks[0].Choices[0].Delta.Role)
	assert.Equal(t, "text before tool", chunks[1].Choices[0].Delta.GetContentString())
	tool := chunks[2].Choices[0].Delta.ToolCalls[0]
	require.NotNil(t, tool.Index)
	assert.Equal(t, 0, *tool.Index)
	assert.Equal(t, "call_1", tool.ID)
	assert.Equal(t, "exec", tool.Function.Name)
	assert.Equal(t, `{"cmd":"ls"}`, tool.Function.Arguments)
	require.NotNil(t, chunks[3].Choices[0].FinishReason)
	assert.Equal(t, "tool_calls", *chunks[3].Choices[0].FinishReason)
	assert.Equal(t, 3, state.Usage.TotalTokens)
}

func TestResponsesStreamEventToChatChunksDoesNotDuplicatePendingArgsWithOutputIndexAndItemID(t *testing.T) {
	state := newTestResponsesStreamState()
	outputIndex := 1

	var chunks []dto.ChatCompletionsStreamResponse
	chunks = append(chunks, mustStreamChunks(t, state, &dto.ResponsesStreamResponse{Type: responsesEventCreated})...)
	chunks = append(chunks, mustStreamChunks(t, state, &dto.ResponsesStreamResponse{
		Type:        responsesEventFunctionArgsDelta,
		OutputIndex: &outputIndex,
		ItemID:      "fc_1",
		Delta:       `{"q":"x"}`,
	})...)
	chunks = append(chunks, mustStreamChunks(t, state, &dto.ResponsesStreamResponse{
		Type:        responsesEventOutputItemAdded,
		OutputIndex: &outputIndex,
		ItemID:      "fc_1",
		Item: &dto.ResponsesOutput{
			Type:   responsesOutputTypeFunctionCall,
			ID:     "fc_1",
			CallId: "call_1",
			Name:   "lookup",
		},
	})...)

	require.Len(t, chunks, 2)
	tool := chunks[1].Choices[0].Delta.ToolCalls[0]
	assert.Equal(t, "call_1", tool.ID)
	assert.Equal(t, "lookup", tool.Function.Name)
	assert.Equal(t, `{"q":"x"}`, tool.Function.Arguments)
	assert.Equal(t, `{"q":"x"}`, state.ChatBillingText())
}

func TestResponsesStreamEventToChatChunksDrainsItemOnlyPendingArgsWhenOutputIndexArrives(t *testing.T) {
	state := newTestResponsesStreamState()
	outputIndex := 1

	var chunks []dto.ChatCompletionsStreamResponse
	chunks = append(chunks, mustStreamChunks(t, state, &dto.ResponsesStreamResponse{Type: responsesEventCreated})...)
	chunks = append(chunks, mustStreamChunks(t, state, &dto.ResponsesStreamResponse{
		Type:   responsesEventFunctionArgsDelta,
		ItemID: "fc_1",
		Delta:  `{"q":"x"}`,
	})...)
	chunks = append(chunks, mustStreamChunks(t, state, &dto.ResponsesStreamResponse{
		Type:        responsesEventOutputItemAdded,
		OutputIndex: &outputIndex,
		ItemID:      "fc_1",
		Item: &dto.ResponsesOutput{
			Type:   responsesOutputTypeFunctionCall,
			CallId: "call_1",
			Name:   "lookup",
		},
	})...)

	require.Len(t, chunks, 2)
	tool := chunks[1].Choices[0].Delta.ToolCalls[0]
	assert.Equal(t, "call_1", tool.ID)
	assert.Equal(t, "lookup", tool.Function.Name)
	assert.Equal(t, `{"q":"x"}`, tool.Function.Arguments)
	assert.Equal(t, `{"q":"x"}`, state.ChatBillingText())
}

func TestResponsesStreamEventToChatChunksCustomToolAndReasoning(t *testing.T) {
	state := newTestResponsesStreamState()
	outputIndex := 0

	chunks := mustStreamChunks(t, state, &dto.ResponsesStreamResponse{
		Type:  responsesEventReasoningTextDelta,
		Delta: "thinking",
	})
	chunks = append(chunks, mustStreamChunks(t, state, &dto.ResponsesStreamResponse{
		Type:        responsesEventOutputItemAdded,
		OutputIndex: &outputIndex,
		Item: &dto.ResponsesOutput{
			Type:   responsesOutputTypeCustomToolCall,
			ID:     "ct_1",
			CallId: "call_custom",
			Name:   "apply_patch",
		},
	})...)
	chunks = append(chunks, mustStreamChunks(t, state, &dto.ResponsesStreamResponse{
		Type:        responsesEventCustomToolInputDelta,
		OutputIndex: &outputIndex,
		Delta:       "patch body",
	})...)
	chunks = append(chunks, mustStreamChunks(t, state, &dto.ResponsesStreamResponse{
		Type: responsesEventIncomplete,
		Response: &dto.OpenAIResponsesResponse{
			IncompleteDetails: &dto.IncompleteDetails{Reason: responsesIncompleteReasonContentFilter},
		},
	})...)

	require.Len(t, chunks, 5)
	assert.Equal(t, "thinking", chunks[1].Choices[0].Delta.GetReasoningContent())
	assert.Equal(t, "apply_patch", chunks[2].Choices[0].Delta.ToolCalls[0].Function.Name)
	assert.Equal(t, "patch body", chunks[3].Choices[0].Delta.ToolCalls[0].Function.Arguments)
	require.NotNil(t, chunks[4].Choices[0].FinishReason)
	assert.Equal(t, "content_filter", *chunks[4].Choices[0].FinishReason)
}

func TestResponsesStreamEventToChatChunksUsesTerminalDoneOutput(t *testing.T) {
	state := newTestResponsesStreamState()
	chunks := mustStreamChunks(t, state, &dto.ResponsesStreamResponse{
		Type: responsesEventDone,
		Response: &dto.OpenAIResponsesResponse{
			Status: []byte(`"completed"`),
			Output: []dto.ResponsesOutput{
				{
					Type: responsesOutputTypeMessage,
					Role: "assistant",
					Content: []dto.ResponsesOutputContent{
						{Type: "output_text", Text: "terminal text"},
					},
				},
				{
					Type:      responsesOutputTypeFunctionCall,
					ID:        "fc_1",
					CallId:    "call_1",
					Name:      "lookup",
					Arguments: []byte(`{"q":"x"}`),
				},
			},
		},
	})

	require.Len(t, chunks, 4)
	assert.Equal(t, "assistant", chunks[0].Choices[0].Delta.Role)
	assert.Equal(t, "terminal text", chunks[1].Choices[0].Delta.GetContentString())
	tool := chunks[2].Choices[0].Delta.ToolCalls[0]
	assert.Equal(t, "lookup", tool.Function.Name)
	assert.Equal(t, `{"q":"x"}`, tool.Function.Arguments)
	require.NotNil(t, chunks[3].Choices[0].FinishReason)
	assert.Equal(t, "tool_calls", *chunks[3].Choices[0].FinishReason)
}

func TestResponsesStreamEventToChatChunksDoesNotResendToolOnTerminalOutput(t *testing.T) {
	state := newTestResponsesStreamState()
	outputIndex := 0

	var chunks []dto.ChatCompletionsStreamResponse
	chunks = append(chunks, mustStreamChunks(t, state, &dto.ResponsesStreamResponse{Type: responsesEventCreated})...)
	chunks = append(chunks, mustStreamChunks(t, state, &dto.ResponsesStreamResponse{
		Type:        responsesEventOutputItemAdded,
		OutputIndex: &outputIndex,
		Item: &dto.ResponsesOutput{
			Type:   responsesOutputTypeFunctionCall,
			ID:     "fc_1",
			CallId: "call_1",
			Name:   "lookup",
		},
	})...)
	chunks = append(chunks, mustStreamChunks(t, state, &dto.ResponsesStreamResponse{
		Type:        responsesEventFunctionArgsDelta,
		OutputIndex: &outputIndex,
		Delta:       `{"q":"x"}`,
	})...)
	chunks = append(chunks, mustStreamChunks(t, state, &dto.ResponsesStreamResponse{
		Type: responsesEventCompleted,
		Response: &dto.OpenAIResponsesResponse{
			Status: []byte(`"completed"`),
			Output: []dto.ResponsesOutput{
				{
					Type:      responsesOutputTypeFunctionCall,
					ID:        "fc_1",
					CallId:    "call_1",
					Name:      "lookup",
					Arguments: []byte(`{"q":"x"}`),
				},
			},
		},
	})...)

	totalArgs := ""
	toolIndexes := map[int]bool{}
	var finishReason string
	for _, chunk := range chunks {
		for _, choice := range chunk.Choices {
			for _, tc := range choice.Delta.ToolCalls {
				require.NotNil(t, tc.Index)
				toolIndexes[*tc.Index] = true
				totalArgs += tc.Function.Arguments
			}
			if choice.FinishReason != nil {
				finishReason = *choice.FinishReason
			}
		}
	}

	assert.Equal(t, map[int]bool{0: true}, toolIndexes)
	assert.Equal(t, `{"q":"x"}`, totalArgs)
	assert.Equal(t, "tool_calls", finishReason)
}

func TestFinalizeResponsesToChatStreamFlushesPendingDeltaOnlyArguments(t *testing.T) {
	state := newTestResponsesStreamState()
	outputIndex := 2
	_, err := ResponsesStreamEventToChatChunks(&dto.ResponsesStreamResponse{
		Type:        responsesEventFunctionArgsDelta,
		OutputIndex: &outputIndex,
		Delta:       `{"pending":true}`,
	}, state)
	require.NoError(t, err)

	chunks := FinalizeResponsesToChatStream(state)
	require.Len(t, chunks, 3)
	tool := chunks[1].Choices[0].Delta.ToolCalls[0]
	assert.Equal(t, "call_output_2", tool.ID)
	assert.Equal(t, `{"pending":true}`, tool.Function.Arguments)
	require.NotNil(t, chunks[2].Choices[0].FinishReason)
	assert.Equal(t, "tool_calls", *chunks[2].Choices[0].FinishReason)
}

func TestResponsesStreamEventToChatChunksFailedEventReturnsError(t *testing.T) {
	for _, eventType := range []string{"error", "response.failed", "response.error"} {
		_, err := ResponsesStreamEventToChatChunks(&dto.ResponsesStreamResponse{Type: eventType}, newTestResponsesStreamState())
		require.ErrorContains(t, err, eventType)
	}
}

func TestResponsesDistinctItemsWithoutOutputIndex(t *testing.T) {
	state := newTestResponsesStreamState()
	buffer := NewResponsesBufferedAccumulator()
	for _, id := range []string{"a", "b"} {
		e := &dto.ResponsesStreamResponse{Type: "response.output_text.done", ItemID: id, Text: "same"}
		buffer.ProcessEvent(e)
		mustStreamChunks(t, state, e)
	}
	response := &dto.OpenAIResponsesResponse{Output: []dto.ResponsesOutput{
		{ID: "b", Type: "message", Content: []dto.ResponsesOutputContent{{Type: "output_text", Text: "same!"}}},
	}}
	mustStreamChunks(t, state, &dto.ResponsesStreamResponse{Type: responsesEventCompleted, Response: response})
	require.NoError(t, buffer.SupplementResponseOutput(response))
	require.Equal(t, "samesame!", ExtractOutputTextFromResponses(response))
	require.Equal(t, "samesame!", state.UsageText())
	require.Equal(t, "samesame!", state.ChatBillingText())
}

func TestResponsesLateIdentityAndOrder(t *testing.T) {
	zero, one := 0, 1
	for _, position := range []*int{nil, &one} {
		state := newTestResponsesStreamState()
		buffer := NewResponsesBufferedAccumulator()
		event := &dto.ResponsesStreamResponse{Type: "response.output_text.done", OutputIndex: position, ItemID: "b", Text: "second"}
		buffer.ProcessEvent(event)
		mustStreamChunks(t, state, event)
		response := &dto.OpenAIResponsesResponse{Output: []dto.ResponsesOutput{
			{Type: "message", ID: "a", Content: []dto.ResponsesOutputContent{{Type: "output_text", Text: "first "}}},
			{Type: "message", ID: "b", Content: []dto.ResponsesOutputContent{{Type: "output_text", Text: "second!"}}},
		}}
		mustStreamChunks(t, state, &dto.ResponsesStreamResponse{Type: responsesEventCompleted, Response: response})
		require.NoError(t, buffer.SupplementResponseOutput(response))
		require.Equal(t, "first second!", state.UsageText())
		require.Equal(t, state.UsageText(), state.ChatBillingText())
		require.Equal(t, state.UsageText(), ExtractOutputTextFromResponses(response))
	}

	state := newTestResponsesStreamState()
	buffer := NewResponsesBufferedAccumulator()
	var calls []dto.ToolCallResponse
	process := func(e *dto.ResponsesStreamResponse) {
		buffer.ProcessEvent(e)
		for _, chunk := range mustStreamChunks(t, state, e) {
			calls = append(calls, chunk.Choices[0].Delta.ToolCalls...)
		}
	}
	process(&dto.ResponsesStreamResponse{Type: responsesEventFunctionArgsDelta, OutputIndex: &zero, Delta: "{"})
	process(&dto.ResponsesStreamResponse{Type: responsesEventFunctionArgsDelta, OutputIndex: &one, ItemID: "b", Delta: "{"})
	process(&dto.ResponsesStreamResponse{Type: responsesEventFunctionArgsDone, ItemID: "a", Arguments: []byte(`"{}"`)})
	process(&dto.ResponsesStreamResponse{Type: responsesEventFunctionArgsDone, ItemID: "b", Arguments: []byte(`"{}"`)})
	response := &dto.OpenAIResponsesResponse{Output: []dto.ResponsesOutput{
		{Type: "function_call", ID: "a", CallId: "call_a", Name: "lookup"},
		{Type: "function_call", ID: "b", CallId: "call_b", Name: "lookup"},
	}}
	process(&dto.ResponsesStreamResponse{Type: responsesEventCompleted, Response: response})
	require.NoError(t, buffer.SupplementResponseOutput(response))
	require.Len(t, calls, 2)
	require.Len(t, response.Output, 2)
	for i, id := range []string{"call_a", "call_b"} {
		require.Equal(t, id, calls[i].ID)
		require.Equal(t, "{}", calls[i].Function.Arguments)
		require.Equal(t, id, response.Output[i].CallId)
		require.Equal(t, "{}", response.Output[i].ArgumentsString())
	}
}

func TestResponsesSequenceReplay(t *testing.T) {
	zero, one := int64(0), int64(1)
	state := newTestResponsesStreamState()
	buffer := NewResponsesBufferedAccumulator()
	for _, seq := range []*int64{&zero, &zero, &one, nil, nil} {
		event := &dto.ResponsesStreamResponse{Type: responsesEventOutputTextDelta, SequenceNumber: seq, Delta: "ha"}
		mustStreamChunks(t, state, event)
		buffer.ProcessEvent(event)
	}
	require.Equal(t, "hahahaha", state.UsageText())
	require.Equal(t, state.UsageText(), ExtractOutputTextFromResponses(&dto.OpenAIResponsesResponse{Output: buffer.BuildOutput()}))
}

func TestResponsesDeferredSnapshots(t *testing.T) {
	zero, one := 0, 1
	item := func(id, text string) dto.ResponsesOutput {
		return dto.ResponsesOutput{Type: "message", ID: id, Content: []dto.ResponsesOutputContent{{Type: "output_text", Text: text}}}
	}
	for _, tc := range []struct {
		name     string
		terminal []dto.ResponsesOutput
		manual   bool
	}{
		{"full", []dto.ResponsesOutput{item("a", "first "), item("b", "second!")}, false},
		{"sparse", []dto.ResponsesOutput{item("b", "second!")}, false},
		{"empty", nil, false},
		{"manual", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := newTestResponsesStreamState()
			buffer := NewResponsesBufferedAccumulator()
			for _, e := range []*dto.ResponsesStreamResponse{
				{Type: responsesEventOutputTextDelta, OutputIndex: &zero, Delta: "fir"},
				{Type: responsesEventOutputTextDelta, OutputIndex: &one, Delta: "sec"},
				{Type: "response.output_text.done", ItemID: "b", Text: "second!"},
				{Type: "response.output_text.done", ItemID: "a", Text: "first "},
			} {
				mustStreamChunks(t, state, e)
				buffer.ProcessEvent(e)
			}
			resp := &dto.OpenAIResponsesResponse{Output: tc.terminal}
			if tc.manual {
				FinalizeResponsesToChatStream(state)
			} else {
				mustStreamChunks(t, state, &dto.ResponsesStreamResponse{Type: responsesEventCompleted, Response: resp})
			}
			require.NoError(t, buffer.SupplementResponseOutput(resp))
			require.Equal(t, "first second!", state.UsageText())
			require.Equal(t, state.UsageText(), state.ChatBillingText())
			require.Equal(t, state.UsageText(), ExtractOutputTextFromResponses(resp))
			require.Empty(t, FinalizeResponsesToChatStream(state))
		})
	}
}

func TestResponsesIDOnlyTerminalOrdering(t *testing.T) {
	state := newTestResponsesStreamState()
	buffer := NewResponsesBufferedAccumulator()
	response := &dto.OpenAIResponsesResponse{Output: []dto.ResponsesOutput{
		{ID: "a", Type: "message", Content: []dto.ResponsesOutputContent{{Type: "output_text", Text: "first "}}},
		{ID: "b", Type: "message", Content: []dto.ResponsesOutputContent{{Type: "output_text", Text: "last"}}},
	}}
	for _, i := range []int{1, 0} {
		item := response.Output[i]
		event := &dto.ResponsesStreamResponse{Type: responsesEventOutputTextDelta, ItemID: item.ID, Delta: item.Content[0].Text}
		buffer.ProcessEvent(event)
		mustStreamChunks(t, state, event)
	}
	mustStreamChunks(t, state, &dto.ResponsesStreamResponse{Type: responsesEventCompleted, Response: response})
	require.NoError(t, buffer.SupplementResponseOutput(response))
	require.Equal(t, "first last", state.UsageText())
	require.Equal(t, state.UsageText(), state.ChatBillingText())
	require.Equal(t, state.UsageText(), ExtractOutputTextFromResponses(response))
}

func TestResponsesDeferredParallelTools(t *testing.T) {
	zero, one := 0, 1
	for _, sparse := range []bool{true, false} {
		state := newTestResponsesStreamState()
		buffer := NewResponsesBufferedAccumulator()
		a := dto.ResponsesOutput{Type: "function_call", ID: "a", CallId: "ca", Name: "find", Arguments: []byte(`{"a":1}`)}
		b := dto.ResponsesOutput{Type: "function_call", ID: "b", CallId: "cb", Name: "save", Arguments: []byte(`{"b":2}`)}
		var calls []dto.ToolCallResponse
		process := func(e *dto.ResponsesStreamResponse) {
			buffer.ProcessEvent(e)
			for _, chunk := range mustStreamChunks(t, state, e) {
				calls = append(calls, chunk.Choices[0].Delta.ToolCalls...)
			}
		}
		process(&dto.ResponsesStreamResponse{Type: responsesEventFunctionArgsDelta, OutputIndex: &zero, Delta: `{"a":`})
		process(&dto.ResponsesStreamResponse{Type: responsesEventFunctionArgsDelta, OutputIndex: &one, Delta: `{"b":`})
		process(&dto.ResponsesStreamResponse{Type: responsesEventOutputItemDone, Item: &b})
		process(&dto.ResponsesStreamResponse{Type: responsesEventOutputItemDone, Item: &a})
		response := &dto.OpenAIResponsesResponse{Output: []dto.ResponsesOutput{a, b}}
		if sparse {
			response.Output = response.Output[1:]
		}
		process(&dto.ResponsesStreamResponse{Type: responsesEventCompleted, Response: response})
		require.NoError(t, buffer.SupplementResponseOutput(response))
		require.Len(t, calls, 2)
		require.Len(t, response.Output, 2)
		for i, want := range []dto.ResponsesOutput{a, b} {
			require.Equal(t, want.CallId, calls[i].ID)
			require.Equal(t, want.ArgumentsString(), calls[i].Function.Arguments)
			require.Equal(t, want.CallId, response.Output[i].CallId)
			require.Equal(t, want.ArgumentsString(), response.Output[i].ArgumentsString())
		}
	}
}

func TestResponsesStreamTextParts(t *testing.T) {
	state := newTestResponsesStreamState()
	buffer := NewResponsesBufferedAccumulator()
	first, second := 0, 1
	for _, event := range []*dto.ResponsesStreamResponse{
		{Type: responsesEventOutputTextDelta, OutputIndex: &first, Delta: "hel"},
		{Type: "response.output_text.done", OutputIndex: &first, Text: "hello"},
		{Type: "response.output_text.done", OutputIndex: &first, Text: "hello"},
		{Type: "response.output_text.done", OutputIndex: &first, ContentIndex: &second, Text: " world"},
		{Type: "response.output_text.done", OutputIndex: &second, Text: "!"},
	} {
		mustStreamChunks(t, state, event)
		buffer.ProcessEvent(event)
	}
	require.Equal(t, "hello world!", state.UsageText())
	resp := &dto.OpenAIResponsesResponse{Output: []dto.ResponsesOutput{{Type: "function_call", Name: "lookup"}}}
	buffer.SupplementResponseOutput(resp)
	buffer.SupplementResponseOutput(resp)
	require.Len(t, resp.Output, 2)
	require.Equal(t, "lookup", resp.Output[0].Name)
	require.Equal(t, "hello world!", ExtractOutputTextFromResponses(resp))
}

func TestResponsesBufferedAccumulatorSupplementsEmptyTerminalOutput(t *testing.T) {
	acc := NewResponsesBufferedAccumulator()
	outputIndex := 1
	acc.ProcessEvent(&dto.ResponsesStreamResponse{Type: responsesEventOutputTextDelta, Delta: "buffered text"})
	acc.ProcessEvent(&dto.ResponsesStreamResponse{
		Type:        responsesEventOutputItemAdded,
		OutputIndex: &outputIndex,
		Item: &dto.ResponsesOutput{
			Type:   responsesOutputTypeFunctionCall,
			ID:     "fc_1",
			CallId: "call_1",
			Name:   "lookup",
		},
	})
	acc.ProcessEvent(&dto.ResponsesStreamResponse{
		Type:        responsesEventFunctionArgsDelta,
		OutputIndex: &outputIndex,
		Delta:       `{"q":"x"}`,
	})

	resp := &dto.OpenAIResponsesResponse{
		Status: []byte(`"completed"`),
		Model:  "gpt-test",
	}
	acc.SupplementResponseOutput(resp)

	chat, _, err := ResponsesResponseToChatCompletionsResponse(resp, "chatcmpl_1")
	require.NoError(t, err)
	assert.Equal(t, "buffered text", chat.Choices[0].Message.StringContent())
	toolCalls := chat.Choices[0].Message.ParseToolCalls()
	require.Len(t, toolCalls, 1)
	assert.Equal(t, `{"q":"x"}`, toolCalls[0].Function.Arguments)
}

func TestResponsesBufferedAccumulatorDoesNotDuplicatePendingArgsWithOutputIndexAndItemID(t *testing.T) {
	acc := NewResponsesBufferedAccumulator()
	outputIndex := 1
	acc.ProcessEvent(&dto.ResponsesStreamResponse{
		Type:        responsesEventFunctionArgsDelta,
		OutputIndex: &outputIndex,
		ItemID:      "fc_1",
		Delta:       `{"q":"x"}`,
	})
	acc.ProcessEvent(&dto.ResponsesStreamResponse{
		Type:        responsesEventOutputItemAdded,
		OutputIndex: &outputIndex,
		ItemID:      "fc_1",
		Item: &dto.ResponsesOutput{
			Type:   responsesOutputTypeFunctionCall,
			ID:     "fc_1",
			CallId: "call_1",
			Name:   "lookup",
		},
	})

	resp := &dto.OpenAIResponsesResponse{
		Status: []byte(`"completed"`),
		Model:  "gpt-test",
	}
	acc.SupplementResponseOutput(resp)

	chat, _, err := ResponsesResponseToChatCompletionsResponse(resp, "chatcmpl_1")
	require.NoError(t, err)
	toolCalls := chat.Choices[0].Message.ParseToolCalls()
	require.Len(t, toolCalls, 1)
	assert.Equal(t, `{"q":"x"}`, toolCalls[0].Function.Arguments)
	assert.Equal(t, "call_1", toolCalls[0].ID)
}

func newTestResponsesStreamState() *ResponsesToChatStreamState {
	state := NewResponsesToChatStreamState("gpt-test", false)
	state.ID = "chatcmpl_test"
	state.Created = 123
	return state
}

func mustStreamChunks(t *testing.T, state *ResponsesToChatStreamState, event *dto.ResponsesStreamResponse) []dto.ChatCompletionsStreamResponse {
	t.Helper()
	chunks, err := ResponsesStreamEventToChatChunks(event, state)
	require.NoError(t, err)
	return chunks
}

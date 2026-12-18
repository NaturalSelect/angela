package agent

import (
	"context"
	"strings"

	"charm.land/fantasy"

	"github.com/NaturalSelect/angela/internal/datamasking"
)

func (l maskingLanguageModel) Stream(ctx context.Context, call fantasy.Call) (fantasy.StreamResponse, error) {
	m, err := l.maskPrompt(ctx, &call.Prompt)
	if err != nil {
		return nil, err
	}
	stream, err := l.LanguageModel.Stream(ctx, call)
	if err != nil {
		return nil, err
	}
	return restoreStream(m, stream), nil
}

type deltaKey struct {
	kind fantasy.StreamPartType
	id   string
}

func restoreStream(m *datamasking.Masker, stream fantasy.StreamResponse) fantasy.StreamResponse {
	return func(yield func(fantasy.StreamPart) bool) {
		pending := make(map[deltaKey]string)
		inputs := make(map[string]*strings.Builder)
		flush := func(key deltaKey) bool {
			tail := pending[key]
			delete(pending, key)
			return tail == "" || yield(fantasy.StreamPart{Type: key.kind, ID: key.id, Delta: tail})
		}
		flushAll := func() bool {
			for key := range pending {
				if !flush(key) {
					return false
				}
			}
			return true
		}
		for part := range stream {
			part.ProviderMetadata = transformSummary(part.ProviderMetadata, m.RestoreText)
			switch part.Type {
			case fantasy.StreamPartTypeTextDelta, fantasy.StreamPartTypeReasoningDelta, fantasy.StreamPartTypeReasoningStart:
				key := deltaKey{part.Type, part.ID}
				if part.Type == fantasy.StreamPartTypeReasoningStart {
					key.kind = fantasy.StreamPartTypeReasoningDelta
				}
				var complete string
				complete, pending[key] = datamasking.SplitPending(pending[key] + part.Delta)
				part.Delta = m.RestoreText(complete)
			case fantasy.StreamPartTypeTextEnd:
				if !flush(deltaKey{fantasy.StreamPartTypeTextDelta, part.ID}) {
					return
				}
			case fantasy.StreamPartTypeReasoningEnd:
				if !flush(deltaKey{fantasy.StreamPartTypeReasoningDelta, part.ID}) {
					return
				}
			case fantasy.StreamPartTypeToolInputDelta:
				// NOTE: Only the complete call is authoritative. Bound preview memory.
				buf, seen := inputs[part.ID]
				if !seen {
					buf = new(strings.Builder)
					inputs[part.ID] = buf
				}
				if buf != nil {
					if buf.Len()+len(part.Delta) <= 4<<20 {
						buf.WriteString(part.Delta)
					} else {
						inputs[part.ID] = nil
					}
				}
				part.Type = fantasy.StreamPartTypeKeepalive
				part.Delta = ""
			case fantasy.StreamPartTypeToolInputEnd, fantasy.StreamPartTypeToolCall:
				if buf := inputs[part.ID]; buf != nil {
					if !yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeToolInputDelta, ID: part.ID, Delta: m.RestoreJSON(buf.String())}) {
						return
					}
				}
				delete(inputs, part.ID)
				part.ToolCallInput = m.RestoreJSON(part.ToolCallInput)
			case fantasy.StreamPartTypeFinish, fantasy.StreamPartTypeError:
				if !flushAll() {
					return
				}
			}
			if !yield(part) {
				return
			}
		}
		flushAll()
	}
}

func (l maskingLanguageModel) StreamObject(ctx context.Context, call fantasy.ObjectCall) (fantasy.ObjectStreamResponse, error) {
	m, err := l.maskPrompt(ctx, &call.Prompt)
	if err != nil {
		return nil, err
	}
	stream, err := l.LanguageModel.StreamObject(ctx, call)
	if err != nil {
		return nil, err
	}
	return func(yield func(fantasy.ObjectStreamPart) bool) {
		var text strings.Builder
		flush := func() bool {
			if text.Len() == 0 {
				return true
			}
			s := m.RestoreJSON(text.String())
			text.Reset()
			return yield(fantasy.ObjectStreamPart{Type: fantasy.ObjectStreamPartTypeTextDelta, Delta: s})
		}
		for part := range stream {
			switch part.Type {
			case fantasy.ObjectStreamPartTypeTextDelta:
				text.WriteString(part.Delta)
				continue
			case fantasy.ObjectStreamPartTypeFinish, fantasy.ObjectStreamPartTypeError:
				if !flush() {
					return
				}
			}
			part.Object = restoreObject(m, part.Object)
			if !yield(part) {
				return
			}
		}
		flush()
	}, nil
}

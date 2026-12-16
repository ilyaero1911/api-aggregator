package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/ilyaero1911/api-aggregator/adapters"
	"github.com/ilyaero1911/api-aggregator/apierr"
	"github.com/ilyaero1911/api-aggregator/billing"
	"github.com/ilyaero1911/api-aggregator/routing"
)

func (s *Service) streamChat(w http.ResponseWriter, r *http.Request, key Key, body chatRequest, gen string, hold int64, reservation billing.Reservation) {
	ctx, cancel := context.WithTimeout(r.Context(), s.deadline(body.Model).Max)
	defer cancel()
	ctx = routing.WithPicked(ctx, s.picked(body.Model, body, r.Header.Get("X-Model-Variant")))
	w.Header().Set("X-Generation-Id", gen)
	wrote := false
	flush, _ := w.(http.Flusher)
	send := func(value any) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		raw, err := json.Marshal(value)
		if err != nil {
			return err
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		wrote = true
		_, err = fmt.Fprintf(w, "data: %s\n\n", raw)
		if flush != nil {
			flush.Flush()
		}
		return err
	}
	chunk := func(delta any, finish any) map[string]any {
		return map[string]any{"id": gen, "object": "chat.completion.chunk", "created": s.now().Unix(), "model": body.Model, "choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}}
	}
	var trace []routing.Attempt
	reply, endpoint, err := s.Router.Model(ctx, body.Model, func(ctx context.Context, endpoint routing.Endpoint) (adapters.Reply, error) {
		result, err := s.Chat(ctx, endpoint, body.canonical(), func(delta adapters.ChatDelta) error {
			if !wrote {
				if err := send(chunk(map[string]any{"role": "assistant"}, nil)); err != nil {
					return err
				}
			}
			return send(chunk(delta, nil))
		})
		if err == nil {
			err = body.canonical().ValidateReply(result)
		}
		if err != nil && wrote {
			return result, fmt.Errorf("%w: %w", routing.ErrAfterFirstByte, err)
		}
		return result, err
	}, &trace)
	if err != nil {
		if !wrote {
			writeErr(w, apierr.As(err))
			return
		}
		_ = s.settle(r.Context(), key, body, endpoint.Provider, reply, reservation, hold, nil)
		_ = send(map[string]any{"error": apierr.As(err)})
		return
	}
	if err = s.settle(r.Context(), key, body, endpoint.Provider, reply, reservation, hold, nil); err != nil {
		if !wrote {
			writeErr(w, apierr.New(apierr.ProviderError, ""))
		} else {
			_ = send(map[string]any{"error": apierr.New(apierr.ProviderError, "")})
		}
		return
	}
	if !wrote {
		if err = send(chunk(map[string]any{"role": "assistant"}, nil)); err != nil {
			return
		}
	}
	finish := reply.Finish
	if finish == "" {
		finish = "stop"
	}
	if len(reply.ToolCalls) > 0 {
		finish = "tool_calls"
	}
	if err = send(chunk(map[string]any{}, finish)); err != nil {
		return
	}
	if body.StreamOptions.IncludeUsage {
		if err = send(map[string]any{"id": gen, "object": "chat.completion.chunk", "created": s.now().Unix(), "model": body.Model, "choices": []any{}, "usage": map[string]int64{"prompt_tokens": reply.Usage.Input, "completion_tokens": reply.Usage.Output, "total_tokens": reply.Usage.Input + reply.Usage.Output}}); err != nil {
			return
		}
	}
	_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	if flush != nil {
		flush.Flush()
	}
	s.remember(key, gen, body.Model, endpoint, reply, len(trace), false)
}

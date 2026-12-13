package gateway

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/ilyaero1911/api-aggregator/adapters"
	"github.com/ilyaero1911/api-aggregator/apierr"
	"github.com/ilyaero1911/api-aggregator/billing"
	"github.com/ilyaero1911/api-aggregator/routing"
)

// Config — параметры процесса. Пустой адрес и неположительный лимит тела не проходят.
type Config struct {
	Addr      string
	BodyLimit int64
}

func ConfigFrom(getenv func(string) string) (Config, error) {
	cfg := Config{Addr: ":8080", BodyLimit: 1 << 20}
	if getenv == nil {
		return cfg, nil
	}
	if addr := strings.TrimSpace(getenv("GATEWAY_ADDR")); addr != "" {
		cfg.Addr = addr
	}
	if raw := strings.TrimSpace(getenv("GATEWAY_BODY_LIMIT")); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n <= 0 {
			return Config{}, errors.New("GATEWAY_BODY_LIMIT должен быть положительным")
		}
		cfg.BodyLimit = n
	}
	return cfg, nil
}

// Key — запись ключа клиента.
type Key struct {
	ID         string
	Account    string
	Active     bool
	Expires    time.Time
	OrgActive  bool
	Management bool
	Models     []string
	DenyModels []string
	Providers  []string
	CIDRs      []string
	RPM        int
	TPM        int
	Budget     int64
	Spent      int64
}

type cachedKey struct {
	key   Key
	until time.Time
}

// Keys — поиск ключа по SHA-256. Кэш сбрасывается сразу при отзыве.
type Keys struct {
	mu      sync.Mutex
	db      map[string]Key
	cache   map[string]cachedKey
	TTL     time.Duration
	dbReads int
}

func NewKeys(ttl time.Duration) *Keys {
	if ttl <= 0 {
		ttl = 30 * time.Second
	}
	return &Keys{db: map[string]Key{}, cache: map[string]cachedKey{}, TTL: ttl}
}

func HashKey(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

func (k *Keys) Put(secret string, key Key) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.db[HashKey(secret)] = key
	delete(k.cache, HashKey(secret))
}

func (k *Keys) Revoke(secret string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	hash := HashKey(secret)
	rec := k.db[hash]
	rec.Active = false
	k.db[hash] = rec
	delete(k.cache, hash)
}

func (k *Keys) Reads() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.dbReads
}

func (k *Keys) Lookup(secret string, now time.Time) (Key, error) {
	if secret == "" {
		return Key{}, apierr.New(apierr.InvalidAPIKey, "")
	}
	hash := HashKey(secret)
	k.mu.Lock()
	defer k.mu.Unlock()
	if item, ok := k.cache[hash]; ok && now.Before(item.until) {
		return accept(item.key, now)
	}
	rec, ok := k.db[hash]
	k.dbReads++
	if !ok {
		return Key{}, apierr.New(apierr.InvalidAPIKey, "")
	}
	k.cache[hash] = cachedKey{key: rec, until: now.Add(k.TTL)}
	return accept(rec, now)
}

func accept(key Key, now time.Time) (Key, error) {
	if !key.Active || !key.OrgActive || (!key.Expires.IsZero() && !now.Before(key.Expires)) {
		return Key{}, apierr.New(apierr.InvalidAPIKey, "")
	}
	return key, nil
}

func secretFrom(r *http.Request) string {
	if key := strings.TrimSpace(r.Header.Get("x-api-key")); key != "" {
		return key
	}
	header := r.Header.Get("Authorization")
	if len(header) > 7 && strings.EqualFold(header[:7], "bearer ") {
		return strings.TrimSpace(header[7:])
	}
	return ""
}

// Mock — ответ учебного провайдера.
type Mock func(ctx context.Context, e routing.Endpoint, model string) (adapters.Reply, error)

// Service — каркас шлюза.
type Service struct {
	Keys        *Keys
	Routes      *routing.Registry
	Router      *routing.Router
	Ledger      *billing.Ledger
	Store       billing.DurableStore
	Hold        int64
	CallTimeout time.Duration
	Mock        Mock
	// Chat receives the complete canonical request; unlike legacy Mock it can
	// translate tool definitions/history and stream argument deltas.
	Chat       func(context.Context, routing.Endpoint, adapters.ChatRequest, func(adapters.ChatDelta) error) (adapters.Reply, error)
	BodyLimit  int64
	Now        func() time.Time
	Vault      *Vault
	Limiter    *Limiter
	Fair       *Fair
	Free       *FreeQuota
	Tiers      map[string]Tier
	Flags      *Flags
	Presets    *Presets
	Catalog    *Catalog
	Idem       *Idem
	Cache      *ResponseCache
	Gens       *Generations
	Abuse      *Abuse
	Policies   map[string]OrgPolicy
	Moderator  func(string) (bool, string)
	StreamMock func(ctx context.Context, model string, emit func(string) error) (adapters.Reply, error)
	Deadlines  map[string]ModelDeadline
	requests   atomic.Int64
}

// ModelDeadline — таймауты одной модели.
type ModelDeadline struct {
	Connect    time.Duration
	FirstToken time.Duration
	Idle       time.Duration
	Max        time.Duration
}

func (s *Service) deadline(model string) ModelDeadline {
	if s.Deadlines != nil {
		if d, ok := s.Deadlines[model]; ok {
			return d
		}
	}
	max := s.CallTimeout
	if max <= 0 {
		max = 2 * time.Second
	}
	return ModelDeadline{Connect: max, FirstToken: max, Idle: max, Max: max}
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Service) Handler() http.Handler {
	r := chi.NewRouter()
	r.Use(s.withMeta)
	r.Get("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	r.Get("/readyz", s.ready)
	r.Get("/metrics", s.metrics)
	r.Post("/v1/chat/completions", s.complete)
	r.Get("/v1/models", s.models)
	r.Get("/v1/models/{model}/endpoints", s.endpoints)
	r.Get("/v1/generation", s.generation)
	r.Get("/v1/key", s.keyInfo)
	r.Post("/v1/keys", s.createKey)
	r.Get("/v1/keys", s.listKeys)
	r.Delete("/v1/keys/{id}", s.deleteKey)
	r.Post("/v1/abuse", s.abuse)
	return r
}

func (s *Service) withMeta(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r = r.WithContext(context.WithValue(r.Context(), requestStartKey{}, s.now()))
		s.requests.Add(1)
		id := r.Header.Get("X-Request-Id")
		if id == "" {
			id = randID()
		}
		w.Header().Set("X-Request-Id", id)
		w.Header().Set("Access-Control-Allow-Origin", "*")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		defer func() {
			if rec := recover(); rec != nil {
				writeErr(w, apierr.New(apierr.ProviderError, "внутренняя ошибка"))
			}
		}()
		limit := s.BodyLimit
		if limit <= 0 {
			limit = 1 << 20
		}
		r.Body = http.MaxBytesReader(w, r.Body, limit)
		next.ServeHTTP(w, r)
	})
}

func (s *Service) ready(w http.ResponseWriter, r *http.Request) {
	if s.Routes == nil {
		writeErr(w, apierr.New(apierr.NoAvailableProvider, "каталог не готов"))
		return
	}
	if health, ok := s.Store.(interface{ Ready(context.Context) error }); ok {
		ctx, cancel := context.WithTimeout(r.Context(), time.Second)
		defer cancel()
		if health.Ready(ctx) != nil {
			writeErr(w, apierr.New(apierr.NoAvailableProvider, "учёт недоступен"))
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
}

func (s *Service) metrics(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = io.WriteString(w, "gateway_requests_total "+strconv.FormatInt(s.requests.Load(), 10)+"\n")
	version := 0
	if s.Catalog != nil {
		s.Catalog.mu.Lock()
		version = s.Catalog.Version
		s.Catalog.mu.Unlock()
	}
	_, _ = io.WriteString(w, "gateway_catalog_version "+strconv.Itoa(version)+"\n")
}

type chatMessage = adapters.Message

type chatRequest struct {
	Model             string          `json:"model"`
	Messages          []chatMessage   `json:"messages"`
	Preset            string          `json:"preset"`
	Stream            bool            `json:"stream"`
	Temperature       *float64        `json:"temperature"`
	Cache             bool            `json:"cache"`
	Tools             []adapters.Tool `json:"tools"`
	ToolChoice        json.RawMessage `json:"tool_choice"`
	ParallelToolCalls *bool           `json:"parallel_tool_calls"`
	MaxTokens         int             `json:"max_tokens"`
	StreamOptions     struct {
		IncludeUsage bool `json:"include_usage"`
	} `json:"stream_options"`
	Models      []string `json:"models"`
	Provider    *Prefs   `json:"provider"`
	StreamUsage bool     `json:"-"`
}

type chatResponse struct {
	ID       string       `json:"id"`
	Object   string       `json:"object"`
	Created  int64        `json:"created"`
	Model    string       `json:"model"`
	Provider string       `json:"provider"`
	Choices  []chatChoice `json:"choices"`
	Usage    struct {
		PromptTokens     int64 `json:"prompt_tokens"`
		CompletionTokens int64 `json:"completion_tokens"`
		CachedTokens     int64 `json:"cached_tokens"`
		ReasoningTokens  int64 `json:"reasoning_tokens"`
		TotalTokens      int64 `json:"total_tokens"`
	} `json:"usage"`
}

type chatChoice struct {
	Index        int    `json:"index"`
	FinishReason string `json:"finish_reason"`
	Message      struct {
		Role      string              `json:"role"`
		Content   any                 `json:"content"`
		ToolCalls []adapters.ToolCall `json:"tool_calls,omitempty"`
	} `json:"message"`
}

func (body chatRequest) canonical() adapters.ChatRequest {
	return adapters.ChatRequest{Model: body.Model, Messages: body.Messages, Tools: body.Tools, ToolChoice: body.ToolChoice, ParallelToolCalls: body.ParallelToolCalls, Temperature: body.Temperature, MaxTokens: body.MaxTokens, Stream: body.Stream}
}

func (s *Service) complete(w http.ResponseWriter, r *http.Request) {
	key, err := s.Keys.Lookup(secretFrom(r), s.now())
	if err != nil {
		writeErr(w, apierr.As(err))
		return
	}
	var body chatRequest
	var input map[string]any
	dec := json.NewDecoder(r.Body)
	dec.UseNumber()
	if err := dec.Decode(&input); err != nil {
		writeErr(w, apierr.New(apierr.InvalidRequest, "тело не JSON"))
		return
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		writeErr(w, apierr.New(apierr.InvalidRequest, "ожидается один JSON-объект"))
		return
	}
	rawInput, _ := json.Marshal(input)
	if err := json.Unmarshal(rawInput, &body); err != nil {
		writeErr(w, apierr.New(apierr.InvalidRequest, "неверный тип параметра запроса"))
		return
	}
	if body.Model == "" || len(body.Messages) == 0 {
		writeErr(w, apierr.New(apierr.InvalidRequest, "нужны model и messages").WithParam("model"))
		return
	}
	if err := body.canonical().Validate(); err != nil {
		writeErr(w, apierr.As(err))
		return
	}
	if stop := s.guardChat(w, r, key, &body); stop {
		return
	}
	if s.Fair != nil {
		defer s.Fair.Release(key.Account)
	}
	cacheKey := requestKey(key.Account, input, body, r.Header.Get("X-Model-Variant"))
	if body.canonical().NeedsTools() {
		if s.Routes != nil && s.Routes.Has(body.Model) && len(s.picked(body.Model, body, r.Header.Get("X-Model-Variant"))) == 0 {
			writeErr(w, apierr.New(apierr.InvalidRequest, "у модели нет подходящего эндпоинта с поддержкой tools").WithParam("tools"))
			return
		}
		if s.Chat == nil {
			writeErr(w, apierr.New(apierr.NoAvailableProvider, "адаптер tool calling не настроен"))
			return
		}
	}
	cacheable := !body.Stream && !body.canonical().NeedsTools() && (body.Cache || (body.Temperature != nil && *body.Temperature == 0))
	gen := r.Header.Get("X-Generation-Id")
	if gen == "" {
		gen = randID()
	}
	idemKey := r.Header.Get("Idempotency-Key")
	if s.Store == nil && s.Idem != nil && idemKey != "" {
		cached, cachedGen, replay, conflict := s.Idem.BeginRequest(key.Account, idemKey, cacheKey, body.Stream, s.now())
		if conflict {
			writeErr(w, apierr.New(apierr.InvalidRequest, "ключ идемпотентности занят или использован для другого запроса"))
			return
		}
		if replay {
			w.Header().Set("X-Generation-Id", cachedGen)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(cached)
			return
		}
		defer func() {
			if !replay {
				s.Idem.Abort(key.Account, idemKey)
			}
		}()
	}
	if s.Cache != nil && cacheable {
		if hit, ok := s.Cache.Get(cacheKey, s.now()); ok {
			var out chatResponse
			if err := json.Unmarshal(hit, &out); err != nil {
				writeErr(w, apierr.New(apierr.ProviderError, "повреждён ответ в кэше"))
				return
			}
			reservation, ok := s.reserve(w, r, key, body, gen, cacheKey, 1)
			if !ok {
				return
			}
			gen = reservation.Generation
			defer s.release(r.Context(), key.Account, reservation)
			out.ID = gen
			raw, _ := json.Marshal(out)
			cachedReply := adapters.Reply{Usage: adapters.Usage{Input: out.Usage.PromptTokens, Output: out.Usage.CompletionTokens, CacheRead: out.Usage.CachedTokens, Reasoning: out.Usage.ReasoningTokens}}
			if err := s.settle(r.Context(), key, body, out.Provider, cachedReply, reservation, 1, raw); err != nil {
				writeErr(w, apierr.New(apierr.ProviderError, "не удалось сохранить учёт"))
				return
			}
			if s.Store == nil && s.Idem != nil && idemKey != "" {
				s.Idem.Finish(key.Account, idemKey, gen, raw, s.now())
				idemKey = ""
			}
			s.remember(key, gen, body.Model, routing.Endpoint{Provider: out.Provider}, adapters.Reply{
				Usage: adapters.Usage{Output: out.Usage.CompletionTokens},
			}, 0, true)
			w.Header().Set("X-Cache", "hit")
			w.Header().Set("X-Generation-Id", gen)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(raw)
			return
		}
	}
	hold := s.Hold
	if hold <= 0 {
		hold = billing.Kopeck
	}
	reservation, ok := s.reserve(w, r, key, body, gen, cacheKey, hold)
	if !ok {
		return
	}
	gen = reservation.Generation
	// Captured reservations make Release a no-op; every other exit, including a
	// provider panic, must return unused funds before the recovery middleware runs.
	defer s.release(r.Context(), key.Account, reservation)
	if s.Store == nil {
		if _, ok := s.Ledger.Captured(gen); ok {
			var replay chatResponse
			replay.ID = gen
			replay.Model = body.Model
			w.Header().Set("X-Generation-Id", gen)
			writeJSON(w, http.StatusOK, replay)
			return
		}
	}
	if body.Stream {
		if s.Chat != nil {
			s.streamChat(w, r, key, body, gen, hold, reservation)
		} else {
			s.stream(w, r, key, body, gen, hold, reservation)
		}
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), s.deadline(body.Model).Max)
	defer cancel()
	if picked := s.picked(body.Model, body, r.Header.Get("X-Model-Variant")); picked != nil {
		ctx = routing.WithPicked(ctx, picked)
	}
	var trace []routing.Attempt
	reply, endpoint, callErr := s.Router.Model(ctx, body.Model, func(ctx context.Context, e routing.Endpoint) (adapters.Reply, error) {
		if s.Chat != nil {
			reply, err := s.Chat(ctx, e, body.canonical(), nil)
			if err == nil {
				err = body.canonical().ValidateReply(reply)
			}
			return reply, err
		}
		if s.Mock == nil {
			return adapters.Reply{}, apierr.New(apierr.NoAvailableProvider, "")
		}
		return s.Mock(ctx, e, body.Model)
	}, &trace)
	if callErr != nil {
		writeErr(w, apierr.As(callErr))
		return
	}
	var out chatResponse
	out.ID = gen
	out.Object = "chat.completion"
	out.Created = s.now().Unix()
	out.Model = body.Model
	out.Provider = endpoint.Provider
	finish := reply.Finish
	if finish == "" {
		finish = "stop"
	}
	if len(reply.ToolCalls) > 0 {
		finish = "tool_calls"
	}
	out.Choices = []chatChoice{{Index: 0, FinishReason: finish}}
	out.Choices[0].Message.Role = "assistant"
	if reply.Text != "" || len(reply.ToolCalls) == 0 {
		out.Choices[0].Message.Content = reply.Text
	}
	out.Choices[0].Message.ToolCalls = reply.ToolCalls
	out.Usage.PromptTokens = reply.Usage.Input
	out.Usage.CompletionTokens = reply.Usage.Output
	out.Usage.CachedTokens = reply.Usage.CacheRead
	out.Usage.ReasoningTokens = reply.Usage.Reasoning
	out.Usage.TotalTokens = reply.Usage.Input + reply.Usage.Output
	w.Header().Set("X-Generation-Id", gen)
	if len(trace) > 0 {
		w.Header().Set("X-Routing-Provider", endpoint.Provider)
		w.Header().Set("X-Routing-Reason", trace[len(trace)-1].Reason)
	}
	raw, _ := json.Marshal(out)
	if err := s.settle(r.Context(), key, body, endpoint.Provider, reply, reservation, hold, raw); err != nil {
		writeErr(w, apierr.New(apierr.ProviderError, "не удалось сохранить учёт"))
		return
	}
	s.remember(key, gen, body.Model, endpoint, reply, len(trace), false)
	if s.Store == nil && s.Idem != nil && idemKey != "" {
		s.Idem.Finish(key.Account, idemKey, gen, raw, s.now())
		idemKey = ""
	}
	if s.Cache != nil && cacheable {
		s.Cache.Put(cacheKey, raw, time.Hour, s.now())
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}

func (s *Service) authorize(w http.ResponseWriter, account, gen, model string, amount int64) bool {
	if err := s.Ledger.Authorize(account, gen, model, amount, s.now()); err != nil {
		if errors.Is(err, billing.ErrFunds) {
			writeErr(w, apierr.New(apierr.InsufficientBalance, ""))
		} else {
			writeErr(w, apierr.New(apierr.InvalidRequest, err.Error()))
		}
		return false
	}
	return true
}

func (s *Service) endpoints(w http.ResponseWriter, r *http.Request) {
	if _, err := s.Keys.Lookup(secretFrom(r), s.now()); err != nil {
		writeErr(w, apierr.As(err))
		return
	}
	model := chi.URLParam(r, "model")
	if s.Routes == nil || !s.Routes.Has(model) {
		writeErr(w, apierr.New(apierr.ModelNotFound, ""))
		return
	}
	writeJSON(w, http.StatusOK, s.Routes.All(model))
}

func writeErr(w http.ResponseWriter, err *apierr.Error) {
	if err == nil {
		err = apierr.New(apierr.ProviderError, "")
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(err.Status)
	_, _ = w.Write(err.JSON())
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func randID() string {
	var buf [8]byte
	_, _ = rand.Read(buf[:])
	return hex.EncodeToString(buf[:])
}

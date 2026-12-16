package gateway

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sync"
	"time"
)

type stored struct {
	body    []byte
	gen     string
	until   time.Time
	pending bool
	stream  bool
	request string
}

// Idem — повтор с тем же ключом возвращает тот же ответ и не вызывает провайдера снова.
type Idem struct {
	mu    sync.Mutex
	items map[[2]string]*stored
	TTL   time.Duration
}

func NewIdem(ttl time.Duration) *Idem {
	if ttl <= 0 {
		ttl = 24 * time.Hour
	}
	return &Idem{items: map[[2]string]*stored{}, TTL: ttl}
}

func (d *Idem) Begin(account, key string, stream bool, now time.Time) (body []byte, gen string, replay bool, conflict bool) {
	return d.BeginRequest(account, key, "", stream, now)
}

// BeginRequest binds a key to the request identity as well as the account.
func (d *Idem) BeginRequest(account, key, request string, stream bool, now time.Time) (body []byte, gen string, replay bool, conflict bool) {
	if key == "" {
		return nil, "", false, false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	id := [2]string{account, key}
	slot := d.items[id]
	// An active request owns its reservation until Finish/Abort. Expiring a
	// pending slot would let its late completion overwrite a newer request.
	if slot != nil && (slot.pending || now.Before(slot.until)) {
		if slot.pending || slot.stream != stream || slot.request != request {
			return nil, "", false, true
		}
		return append([]byte(nil), slot.body...), slot.gen, true, false
	}
	d.items[id] = &stored{until: now.Add(d.TTL), pending: true, stream: stream, request: request}
	return nil, "", false, false
}

func (d *Idem) Abort(account, key string) {
	if key == "" {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	id := [2]string{account, key}
	slot := d.items[id]
	if slot != nil && slot.pending {
		delete(d.items, id)
	}
}

func (d *Idem) Finish(account, key, gen string, body []byte, now time.Time) {
	if key == "" {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	id := [2]string{account, key}
	slot := d.items[id]
	if slot == nil {
		slot = &stored{}
	}
	d.items[id] = &stored{body: append([]byte(nil), body...), gen: gen, until: now.Add(d.TTL), stream: slot.stream, request: slot.request}
}

type cacheItem struct {
	body  []byte
	until time.Time
}

// ResponseCache — точное совпадение запроса внутри организации.
type ResponseCache struct {
	mu    sync.Mutex
	items map[string]cacheItem
}

func NewResponseCache() *ResponseCache { return &ResponseCache{items: map[string]cacheItem{}} }

func CacheKey(account, model string, temperature float64, raw string) string {
	// JSON field boundaries cannot collide with newlines in user input.
	data, _ := json.Marshal([]any{account, model, temperature, raw})
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]) + ":" + account
}

// requestKey includes the complete client payload, even parameters not yet
// represented by chatRequest, and the effective request after preset resolution.
func requestKey(account string, input map[string]any, body chatRequest, variant string) string {
	raw, _ := json.Marshal(struct {
		Input     map[string]any
		Effective chatRequest
		Variant   string
	}{input, body, variant})
	return CacheKey(account, body.Model, 0, string(raw))
}

func (c *ResponseCache) Get(key string, now time.Time) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	item, ok := c.items[key]
	if !ok || !now.Before(item.until) {
		return nil, false
	}
	return append([]byte(nil), item.body...), true
}

func (c *ResponseCache) Put(key string, body []byte, ttl time.Duration, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.items[key] = cacheItem{body: append([]byte(nil), body...), until: now.Add(ttl)}
}

// Generation — оперативный след запроса для GET /v1/generation.
type Generation struct {
	ID        string
	Account   string
	Model     string
	Provider  string
	Endpoint  string
	Tokens    int64
	Cost      int64
	LatencyMS int64
	TTFTMS    int64
	Finish    string
	Status    string
	Attempts  int
	Reason    string
	CacheHit  bool
}

type Generations struct {
	mu    sync.Mutex
	items map[string]Generation
}

func NewGenerations() *Generations { return &Generations{items: map[string]Generation{}} }

func (g *Generations) Put(item Generation) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.items[item.ID] = item
}

func (g *Generations) Get(account, id string) (Generation, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	item, ok := g.items[id]
	if !ok || item.Account != account {
		return Generation{}, false
	}
	return item, true
}

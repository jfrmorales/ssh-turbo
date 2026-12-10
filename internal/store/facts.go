package store

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"github.com/jfrmorales/ssh-turbo/internal/config"
	"github.com/jfrmorales/ssh-turbo/internal/jsonx"
)

// FactsCache is a disk-backed TTL cache of host system facts.
type FactsCache struct {
	Path       string
	TTLSeconds int
}

// NewFactsCache creates a cache; an empty path uses <cache dir>/facts.json.
func NewFactsCache(path string, ttlSeconds int) *FactsCache {
	if path == "" {
		path = filepath.Join(config.CacheDir(), "facts.json")
	}
	return &FactsCache{Path: path, TTLSeconds: max(0, ttlSeconds)}
}

func (c *FactsCache) loadAll() map[string]any {
	raw, err := os.ReadFile(c.Path)
	if err != nil {
		return map[string]any{}
	}
	var data map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&data); err != nil || data == nil {
		return map[string]any{}
	}
	return data
}

func (c *FactsCache) saveAll(data map[string]any) error {
	if err := os.MkdirAll(filepath.Dir(c.Path), 0o700); err != nil {
		return err
	}
	tmp := c.Path
	if ext := filepath.Ext(tmp); ext != "" {
		tmp = tmp[:len(tmp)-len(ext)]
	}
	tmp += ".tmp"
	text := jsonx.Dumps(data, 2, true)
	if err := os.WriteFile(tmp, []byte(text), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, c.Path)
}

// Get returns cached facts for host, or nil when missing, corrupt or expired.
func (c *FactsCache) Get(host string) *jsonx.OrderedMap {
	record, ok := c.loadAll()[host].(map[string]any)
	if !ok {
		return nil
	}
	ts, ok := record["cached_at"].(json.Number)
	if !ok {
		return nil
	}
	tsf, err := ts.Float64()
	if err != nil {
		return nil
	}
	if c.TTLSeconds > 0 && (float64(time.Now().UnixNano())/1e9-tsf) > float64(c.TTLSeconds) {
		return nil
	}
	facts, ok := record["facts"].(map[string]any)
	if !ok {
		return nil
	}
	return jsonx.FromMapSorted(facts)
}

// Set stores facts for host and returns the payload with cached_at added.
func (c *FactsCache) Set(host string, facts *jsonx.OrderedMap) *jsonx.OrderedMap {
	data := c.loadAll()
	now := time.Now()
	payload := facts.Clone()
	payload.Set("cached_at", now.Unix())
	data[host] = map[string]any{
		"cached_at": float64(now.UnixNano()) / 1e9,
		"facts":     payload.ToMap(),
	}
	_ = c.saveAll(data)
	return payload
}

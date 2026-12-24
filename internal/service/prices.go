package service

import (
	_ "embed"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"go.yaml.in/yaml/v3"
)

// API-equivalent cost (changes/agent-runs.md, 5. Cost): tokens times the model's price
// on that day, from prices.yaml. On a subscription nothing is billed per token; the
// number is what makes beads, prompts and models comparable.

//go:embed prices.yaml
var pricesYAML []byte

type price struct {
	Model        string  `yaml:"model"`
	From         string  `yaml:"from"`
	Input        float64 `yaml:"input"`
	Output       float64 `yaml:"output"`
	CacheWrite5m float64 `yaml:"cache_write_5m"`
	CacheWrite1h float64 `yaml:"cache_write_1h"`
	CacheRead    float64 `yaml:"cache_read"`
	FastInput    float64 `yaml:"fast_input"`
	FastOutput   float64 `yaml:"fast_output"`
	LongOver     int64   `yaml:"long_over"`
	LongInput    float64 `yaml:"long_input"`
	LongOutput   float64 `yaml:"long_output"`
	LongCW5m     float64 `yaml:"long_cache_write_5m"`
	LongCW1h     float64 `yaml:"long_cache_write_1h"`
	LongCR       float64 `yaml:"long_cache_read"`
	from         time.Time
}

var (
	pricesOnce sync.Once
	prices     map[string][]price // model → entries, oldest first
)

func loadPrices() {
	var ps []price
	if err := yaml.Unmarshal(pricesYAML, &ps); err != nil {
		panic("prices.yaml: " + err.Error())
	}
	prices = map[string][]price{}
	for _, p := range ps {
		t, err := time.Parse("2006-01-02", p.From)
		if err != nil {
			panic("prices.yaml: " + p.Model + ": " + err.Error())
		}
		p.from = t
		prices[p.Model] = append(prices[p.Model], p)
	}
	for _, v := range prices {
		sort.Slice(v, func(i, j int) bool { return v[i].from.Before(v[j].from) })
	}
}

var modelSuffix = regexp.MustCompile(`(-\d{8}|\[[^\]]*\])$`)

// baseModel is a model id without a date or context suffix (claude-haiku-4-5-20251001,
// claude-opus-5-5[1m]).
func baseModel(m string) string {
	m = strings.TrimSpace(m)
	for {
		n := modelSuffix.ReplaceAllString(m, "")
		if n == m {
			return m
		}
		m = n
	}
}

func priceAt(model string, at time.Time) *price {
	pricesOnce.Do(loadPrices)
	var hit *price
	for i, p := range prices[baseModel(model)] {
		if !p.from.After(at) {
			hit = &prices[baseModel(model)][i]
		}
	}
	return hit
}

// SessionMessage is one model response's usage, as the uploader read it from the
// transcript (each response once, by its message id).
type SessionMessage struct {
	At           time.Time `json:"at"`
	Model        string    `json:"model"`
	Input        int64     `json:"input"`
	Output       int64     `json:"output"`
	CacheWrite5m int64     `json:"cache_write_5m"`
	CacheWrite1h int64     `json:"cache_write_1h"`
	CacheRead    int64     `json:"cache_read"`
	Fast         bool      `json:"fast,omitempty"`
	CostUSD      *float64  `json:"cost_usd,omitempty"` // docver's, on upload
}

func (m SessionMessage) tokens() int64 {
	return m.Input + m.Output + m.CacheWrite5m + m.CacheWrite1h + m.CacheRead
}

// cost of one message; ok false when its model has no price on its day.
func (m SessionMessage) cost() (float64, bool) {
	if m.tokens() == 0 {
		return 0, true // e.g. Claude Code's <synthetic> messages
	}
	p := priceAt(m.Model, m.At)
	if p == nil {
		return 0, false
	}
	in, out, cw5, cw1, cr := p.Input, p.Output, p.CacheWrite5m, p.CacheWrite1h, p.CacheRead
	if p.LongOver > 0 && m.Input+m.CacheWrite5m+m.CacheWrite1h+m.CacheRead > p.LongOver {
		in, out, cw5, cw1, cr = p.LongInput, p.LongOutput, p.LongCW5m, p.LongCW1h, p.LongCR
	}
	if m.Fast && p.FastInput > 0 {
		// Fast mode's premium scales every input category by the same factor.
		f := p.FastInput / p.Input
		in, out, cw5, cw1, cr = p.FastInput, p.FastOutput, cw5*f, cw1*f, cr*f
	}
	const M = 1e6
	return float64(m.Input)*in/M + float64(m.Output)*out/M + float64(m.CacheWrite5m)*cw5/M +
		float64(m.CacheWrite1h)*cw1/M + float64(m.CacheRead)*cr/M, true
}

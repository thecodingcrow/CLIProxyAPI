package modelusage

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/pricing"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

const (
	// FileName is the JSON state file, placed in WRITABLE_PATH or next to the config file.
	// No .json extension: the config dir may be the auth dir, where *.json files load as credentials.
	FileName = "model-usage.state"
	// FlushInterval is how often a dirty aggregator is written while persistence runs.
	FlushInterval = 60 * time.Second
	// Cost, node and day fields are additive under version 1, so a binary without them still reads the file:
	// it sums the series of one key across nodes.
	fileVersion = 1
)

type fileState struct {
	Version int `json:"version"`
	// Priced marks counters with cost fields; a file without it (older binary) loads backfilled at list price.
	Priced bool         `json:"priced,omitempty"`
	Since  time.Time    `json:"since"`
	Series []fileSeries `json:"series"`
	// Accounts is the claude cost per credential; unpriced files have none.
	Accounts []fileAccount `json:"accounts,omitempty"`
	// CostSince is the start of per-account cost tracking; older priced files lack it.
	CostSince time.Time `json:"cost_since"`
	// NodeSince is the first day a request named a node.
	NodeSince string `json:"node_since,omitempty"`
	// Nodes are the accepted node names, including those whose keys were evicted.
	Nodes []string `json:"nodes,omitempty"`
}

type fileAccount struct {
	AuthIndex string   `json:"auth_index"`
	Fable     bool     `json:"fable,omitempty"`
	LastID    int64    `json:"last_id"`
	Buckets   []bucket `json:"buckets"`
	// TotalCostUSDMicros is cumulative since cost_since; absent in older files, where the buckets hold it all.
	TotalCostUSDMicros int64     `json:"total_cost_usd_micros,omitempty"`
	Baseline           *baseline `json:"baseline,omitempty"`
	// BestFit outlives windows; older files lack it.
	BestFit *fit `json:"best_fit,omitempty"`
}

type fileSeries struct {
	Provider string   `json:"provider"`
	Model    string   `json:"model"`
	Subagent bool     `json:"subagent"`
	LastID   int64    `json:"last_id"`
	Total    Counters `json:"total"`
	Buckets  []bucket `json:"buckets"`
	Node     string   `json:"node,omitempty"`
	// Days always covers the buckets; a file without it (older binary) seeds the days from them.
	Days []dayCounters `json:"days,omitempty"`
}

// StatePath resolves the state file: WRITABLE_PATH when set, else the config file's directory, else "" (no persistence).
func StatePath(configPath string) string {
	if writable := util.WritablePath(); writable != "" {
		return filepath.Join(writable, FileName)
	}
	if configPath == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(configPath), FileName)
}

// Open merges the state file at path into a and makes it the Flush target.
// A missing file means empty state; an unreadable or corrupt one is renamed to .bak and ignored.
func (a *Aggregator) Open(path string) {
	a.mu.Lock()
	a.path = path
	a.mu.Unlock()

	data, errRead := os.ReadFile(path)
	if errors.Is(errRead, fs.ErrNotExist) {
		return
	}
	var state fileState
	errParse := errRead
	if errParse == nil {
		errParse = json.Unmarshal(data, &state)
	}
	if errParse == nil && state.Version != fileVersion {
		errParse = fmt.Errorf("unsupported version %d", state.Version)
	}
	if errParse != nil {
		log.WithError(errParse).Warnf("model usage: ignoring unreadable state %s, starting empty", path)
		if errRename := os.Rename(path, path+".bak"); errRename != nil {
			log.WithError(errRename).Warnf("model usage: failed to keep %s as .bak", path)
		}
		return
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	currentID := coreauth.RecentRequestBucketID(now)
	today := dayOf(currentID, now.Location())
	for _, node := range state.Nodes {
		a.acceptNodeLocked(node)
	}
	for _, fsr := range state.Series {
		if !state.Priced {
			backfill(&fsr, state.Since)
		}
		s := a.seriesLocked(Key{Provider: fsr.Provider, Model: fsr.Model, Subagent: fsr.Subagent, Node: a.acceptNodeLocked(fsr.Node)})
		// IDs ahead of the clock (file written by a clock running ahead) count in the current bucket, days ahead of it today.
		for _, b := range fsr.Buckets {
			s.add(min(b.ID, currentID), b.Counters, currentID)
			if len(fsr.Days) == 0 {
				s.addDay(dayOf(min(b.ID, currentID), now.Location()), b.Counters)
			}
		}
		for _, d := range fsr.Days {
			s.addDay(min(d.Day, today), d.Counters)
		}
		s.pruneDays(firstKeptDay(now))
		s.total.add(fsr.Total)
		s.lastID = max(s.lastID, min(fsr.LastID, currentID))
	}
	if state.NodeSince != "" {
		a.noteNodeLocked(min(state.NodeSince, today))
	}
	trackedSince := state.CostSince
	for _, fa := range state.Accounts {
		acc := a.accountLocked(accountKey{AuthIndex: fa.AuthIndex, Fable: fa.Fable})
		var sum int64
		for _, b := range fa.Buckets {
			acc.add(min(b.ID, currentID), b.Counters, currentID)
			sum += b.CostUSDMicros
			// Without cost_since, the oldest bucket is the latest tracking can have started.
			if start := time.Unix(b.ID*BucketSeconds, 0); state.CostSince.IsZero() && (trackedSince.IsZero() || start.Before(trackedSince)) {
				trackedSince = start
			}
		}
		acc.total.CostUSDMicros += max(fa.TotalCostUSDMicros, sum)
		acc.lastID = max(acc.lastID, min(fa.LastID, currentID))
		if fa.Baseline != nil {
			acc.base = fa.Baseline
		}
		if fa.BestFit != nil && (acc.bestFit == nil || fa.BestFit.DeltaCostMicros > acc.bestFit.DeltaCostMicros) {
			acc.bestFit = fa.BestFit
		}
	}
	if state.Priced && !trackedSince.IsZero() && trackedSince.Before(a.costSince) {
		a.costSince = trackedSince
	}
	if !state.Since.IsZero() && (a.since.IsZero() || state.Since.Before(a.since)) {
		a.since = state.Since
	}
}

// Flush writes the state atomically (temp file + rename) when it changed since the last flush.
func (a *Aggregator) Flush() error {
	a.flushMu.Lock()
	defer a.flushMu.Unlock()

	a.mu.Lock()
	if a.path == "" || !a.dirty {
		a.mu.Unlock()
		return nil
	}
	state := fileState{Version: fileVersion, Priced: true, Since: a.since, CostSince: a.costSince, NodeSince: a.nodeSince, Nodes: slices.Sorted(maps.Keys(a.nodes)), Series: make([]fileSeries, 0, len(a.series))}
	now := a.now()
	currentID := coreauth.RecentRequestBucketID(now)
	firstKept := firstKeptDay(now)
	for key, s := range a.series {
		s.prune(currentID) // idle keys get no write that would prune them
		s.pruneDays(firstKept)
		state.Series = append(state.Series, fileSeries{
			Provider: key.Provider, Model: key.Model, Subagent: key.Subagent,
			LastID: s.lastID, Total: s.total, Buckets: s.buckets, Node: key.Node, Days: s.days,
		})
	}
	for key, acc := range a.accounts {
		acc.prune(currentID)
		// Idle 7 days with no running window: nothing left to rate.
		if len(acc.buckets) == 0 && acc.bestFit == nil && (acc.base == nil || !acc.base.ResetsAt.After(a.now())) {
			delete(a.accounts, key)
			continue
		}
		state.Accounts = append(state.Accounts, fileAccount{
			AuthIndex: key.AuthIndex, Fable: key.Fable, LastID: acc.lastID, Buckets: acc.buckets,
			TotalCostUSDMicros: acc.total.CostUSDMicros, Baseline: acc.base, BestFit: acc.bestFit,
		})
	}
	data, errMarshal := json.Marshal(state)
	path := a.path
	a.dirty = false
	a.mu.Unlock()

	errWrite := errMarshal
	if errWrite == nil {
		errWrite = writeAtomic(path, data)
	}
	if errWrite != nil {
		a.mu.Lock()
		a.dirty = true
		a.mu.Unlock()
		return fmt.Errorf("model usage: flush %s: %w", path, errWrite)
	}
	return nil
}

func writeAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	_, errWrite := tmp.Write(data)
	if errWrite == nil {
		errWrite = tmp.Sync()
	}
	if errClose := tmp.Close(); errWrite == nil {
		errWrite = errClose
	}
	if errWrite == nil {
		errWrite = os.Rename(tmpName, path)
	}
	if errWrite != nil {
		if errRemove := os.Remove(tmpName); errRemove != nil && !errors.Is(errRemove, fs.ErrNotExist) {
			log.WithError(errRemove).Warnf("model usage: failed to remove %s", tmpName)
		}
	}
	return errWrite
}

// StartPersistence opens path and flushes every FlushInterval until StopPersistence; no-op for "" or when running.
func (a *Aggregator) StartPersistence(path string) {
	if path == "" {
		return
	}
	a.loopMu.Lock()
	defer a.loopMu.Unlock()
	if a.stop != nil {
		return
	}
	a.Open(path)
	log.Infof("model usage: persisting to %s", path)
	stop, done := make(chan struct{}), make(chan struct{})
	a.stop, a.done = stop, done
	go func() {
		defer close(done)
		ticker := time.NewTicker(FlushInterval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				if err := a.Flush(); err != nil {
					log.WithError(err).Warn("model usage: periodic flush failed")
				}
			}
		}
	}()
}

// StopPersistence ends the flush loop and writes a final flush.
func (a *Aggregator) StopPersistence() {
	a.loopMu.Lock()
	defer a.loopMu.Unlock()
	if a.stop == nil {
		return
	}
	close(a.stop)
	<-a.done
	a.stop, a.done = nil, nil
	if err := a.Flush(); err != nil {
		log.WithError(err).Warn("model usage: final flush failed")
	}
}

// backfill prices unpriced counters with the price valid on each bucket's day. Unpriced files merge cache reads and writes
// into cached_tokens, so all of it is priced as reads, and per-request long-context tiers are lost: partial.
// Total history older than the buckets has no date and is priced at the tracking start.
func backfill(fsr *fileSeries, since time.Time) {
	retained := Counters{}
	for i := range fsr.Buckets {
		b := &fsr.Buckets[i].Counters
		retained.add(*b)
		priceUnpriced(b, fsr.Model, time.Unix(fsr.Buckets[i].ID*BucketSeconds, 0))
	}
	older := fsr.Total
	older.Requests -= retained.Requests
	older.InputTokens -= retained.InputTokens
	older.CachedTokens -= retained.CachedTokens
	older.OutputTokens -= retained.OutputTokens
	priceUnpriced(&older, fsr.Model, since)
	priceUnpriced(&fsr.Total, fsr.Model, since) // flags the total and counts its unpriced requests
	fsr.Total.CostUSDMicros = older.CostUSDMicros
	for _, b := range fsr.Buckets {
		fsr.Total.CostUSDMicros += b.CostUSDMicros
	}
}

func priceUnpriced(c *Counters, model string, at time.Time) {
	if c.Requests <= 0 {
		return
	}
	c.CostPartial = true
	entry, ok := pricing.Default.Lookup(model, at)
	if !ok {
		c.UnpricedRequests = c.Requests
		return
	}
	// Base prices: a long-context tier is per request, and a sum of requests says nothing about one.
	c.CostUSDMicros = entry.Prices.Cost(pricing.Usage{
		Input:     max(0, c.InputTokens-c.CachedTokens),
		CacheRead: max(0, c.CachedTokens),
		Output:    max(0, c.OutputTokens),
	})
}

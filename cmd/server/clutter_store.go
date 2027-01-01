package main

// clutterStore is the fetch-on-demand memory cache behind the clutter layers
// (tree canopy blocks, building regions): what sits on top of the bare
// terrain srtmSource serves. It follows that source's safety model, since it
// runs inside the same public web server and nothing touches disk:
//
//   - One load per key however many requests ask; a load runs detached from
//     its callers, so one that leaves still finds the value on its retry.
//   - Loads start only within a rolling budget (srtmBudget) and a fixed
//     number run at once.
//   - An upstream failure (429, 5xx, transport error) opens the srtmBackoff
//     cooldown ladder, which pauses every load of this store.
//   - A key whose data does not exist, or whose body is unusable, is
//     negative-cached and has no value: callers report "no data" there,
//     never "nothing in the way".

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"sync"
	"time"
)

// clutterOutcome is how one fetch ended.
type clutterOutcome int

const (
	clutterLoaded   clutterOutcome = iota // a value to cache
	clutterAbsent                         // the data does not exist (404, empty): long negative cache
	clutterUnusable                       // answered, but not with usable data: short negative cache
	clutterUpstream                       // the server or the path to it is unwell: cooldown
)

const (
	clutterAbsentTTL   = 24 * time.Hour
	clutterUnusableTTL = 10 * time.Minute
	clutterNegMax      = 4096
	clutterSlotWait    = 30 * time.Second
	clutterMaxErrDrain = 4096
)

var errClutterBusy = errors.New("clutter: fetch budget exhausted")

// clutterFetch loads one key. err describes any outcome but clutterLoaded,
// for the log; it never holds the URL.
type clutterFetch[K comparable, V any] func(ctx context.Context, k K) (v V, outcome clutterOutcome, err error)

type clutterLoad[V any] struct {
	done chan struct{}
	val  V
	has  bool  // false with a nil err: no data for this key
	err  error // errClutterBusy or errTerrainUnavailable
}

type clutterStore[K comparable, V any] struct {
	name    string // log prefix, e.g. "canopy block"
	label   func(K) string
	fetch   clutterFetch[K, V]
	timeout time.Duration
	now     func() time.Time
	sem     chan struct{}

	mu      sync.Mutex
	cache   *lru[K, V]
	neg     map[K]time.Time
	loading map[K]*clutterLoad[V]
	fails   int
	coolTo  time.Time
	budget  srtmBudget
}

type clutterStoreOpts[K comparable, V any] struct {
	Name       string
	Label      func(K) string
	Fetch      clutterFetch[K, V]
	Timeout    time.Duration
	Concurrent int
	MaxItems   int
	MaxBytes   int
	SizeOf     func(K, V) int
	PerMinute  int
	PerHour    int
}

func newClutterStore[K comparable, V any](o clutterStoreOpts[K, V]) *clutterStore[K, V] {
	return &clutterStore[K, V]{
		name:    o.Name,
		label:   o.Label,
		fetch:   o.Fetch,
		timeout: o.Timeout,
		now:     time.Now,
		sem:     make(chan struct{}, max(o.Concurrent, 1)),
		cache:   newLRU[K, V](o.MaxItems, o.MaxBytes, o.SizeOf),
		neg:     make(map[K]time.Time),
		loading: make(map[K]*clutterLoad[V]),
		budget:  srtmBudget{perMinute: o.PerMinute, perHour: o.PerHour},
	}
}

// clutterSet is a set of keys as get found them.
type clutterSet[K comparable, V any] struct {
	vals    map[K]V    // resident
	none    map[K]bool // known to have no data
	loading []K        // a load is running (started by this call or an earlier one)
	refused []K        // not loading, and over what the budget admits now
}

// get looks keys up in one pass, marking the cached ones used. With start it
// then charges for and starts the loads the budget admits: charge is called
// once, under the store's lock, with the number of loads this call would
// start, and when it refuses nothing starts and get reports false. A nil
// charge is free. Without start, keys that are not loading are refused.
func (s *clutterStore[K, V]) get(keys []K, start bool, charge func(starts int) bool) (clutterSet[K, V], bool) {
	set := clutterSet[K, V]{vals: make(map[K]V, len(keys)), none: make(map[K]bool)}
	var toStart []K
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	room := -1
	for _, k := range keys {
		if v, ok := s.cache.Get(k); ok {
			set.vals[k] = v
			continue
		}
		if s.negLocked(k, now) {
			set.none[k] = true
			continue
		}
		if _, running := s.loading[k]; running {
			set.loading = append(set.loading, k)
			continue
		}
		if room < 0 {
			room = 0
			if start && !now.Before(s.coolTo) {
				room = s.budget.room(now)
			}
		}
		if len(toStart) == room {
			set.refused = append(set.refused, k)
			continue
		}
		toStart = append(toStart, k)
	}
	if len(toStart) > 0 && charge != nil && !charge(len(toStart)) {
		return set, false
	}
	for _, k := range toStart {
		s.startLocked(k)
		set.loading = append(set.loading, k)
	}
	return set, true
}

// wait blocks until the loads of keys have ended, ctx ends or d passes.
func (s *clutterStore[K, V]) wait(ctx context.Context, keys []K, d time.Duration) {
	s.mu.Lock()
	loads := make([]*clutterLoad[V], 0, len(keys))
	for _, k := range keys {
		if ld := s.loading[k]; ld != nil {
			loads = append(loads, ld)
		}
	}
	s.mu.Unlock()
	timer := time.NewTimer(d)
	defer timer.Stop()
	for _, ld := range loads {
		select {
		case <-ld.done:
		case <-timer.C:
			return
		case <-ctx.Done():
			return
		}
	}
}

// one returns k's value, loading it when needed and waiting for that. has is
// false with a nil error for a key without data.
func (s *clutterStore[K, V]) one(ctx context.Context, k K) (v V, has bool, err error) {
	s.mu.Lock()
	if v, ok := s.cache.Get(k); ok {
		s.mu.Unlock()
		return v, true, nil
	}
	now := s.now()
	if s.negLocked(k, now) {
		s.mu.Unlock()
		return v, false, nil
	}
	ld := s.loading[k]
	if ld == nil {
		if now.Before(s.coolTo) {
			s.mu.Unlock()
			return v, false, errClutterBusy
		}
		ld = s.startLocked(k)
	}
	s.mu.Unlock()
	select {
	case <-ld.done:
		return ld.val, ld.has, ld.err
	case <-ctx.Done():
		return v, false, ctx.Err()
	}
}

// drop forgets a cached value, so its next use loads it again.
func (s *clutterStore[K, V]) drop(k K) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cache.Remove(k)
}

func (s *clutterStore[K, V]) negLocked(k K, now time.Time) bool {
	exp, ok := s.neg[k]
	if !ok {
		return false
	}
	if now.Before(exp) {
		return true
	}
	delete(s.neg, k)
	return false
}

func (s *clutterStore[K, V]) startLocked(k K) *clutterLoad[V] {
	ld := &clutterLoad[V]{done: make(chan struct{})}
	s.loading[k] = ld
	go func() {
		ld.val, ld.has, ld.err = s.load(k)
		s.mu.Lock()
		delete(s.loading, k)
		s.mu.Unlock()
		close(ld.done)
	}()
	return ld
}

// load runs on its own goroutine, so it must never panic out.
func (s *clutterStore[K, V]) load(k K) (v V, has bool, err error) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[clutter] %s %s: panic: %v", s.name, s.label(k), r)
			var zero V
			v, has, err = zero, false, errTerrainUnavailable
		}
	}()
	// Admission comes before the slot wait, so the budget bounds the queue.
	s.mu.Lock()
	now := s.now()
	admitted := !now.Before(s.coolTo) && s.budget.take(now)
	s.mu.Unlock()
	if !admitted {
		return v, false, errClutterBusy
	}
	slot := time.NewTimer(clutterSlotWait)
	defer slot.Stop()
	select {
	case s.sem <- struct{}{}:
	case <-slot.C:
		return v, false, errClutterBusy
	}
	defer func() { <-s.sem }()

	ctx, cancel := context.WithTimeout(context.Background(), s.timeout)
	defer cancel()
	start := time.Now()
	val, outcome, ferr := s.fetch(ctx, k)
	switch outcome {
	case clutterLoaded:
		s.mu.Lock()
		s.fails = 0
		delete(s.neg, k)
		s.cache.Put(k, val)
		s.mu.Unlock()
		log.Printf("[clutter] %s %s loaded in %s", s.name, s.label(k), time.Since(start).Round(time.Millisecond))
		return val, true, nil
	case clutterUpstream:
		d := s.openCooldown()
		log.Printf("[clutter] %s %s: %v; these downloads are paused for %s", s.name, s.label(k), ferr, d)
		return v, false, errTerrainUnavailable
	}
	ttl := clutterAbsentTTL
	if outcome == clutterUnusable {
		ttl = clutterUnusableTTL
	}
	s.putNone(k, ttl)
	log.Printf("[clutter] %s %s: %v; no data there for %s", s.name, s.label(k), ferr, ttl)
	return v, false, nil
}

func (s *clutterStore[K, V]) openCooldown() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if now.Before(s.coolTo) {
		return s.coolTo.Sub(now)
	}
	d := srtmBackoff[min(s.fails, len(srtmBackoff)-1)]
	s.fails++
	s.coolTo = now.Add(d)
	return d
}

// putNone remembers for ttl a key without data. A full negative cache drops
// its expired entries, then the one closest to expiry.
func (s *clutterStore[K, V]) putNone(k K, ttl time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if _, ok := s.neg[k]; !ok && len(s.neg) >= clutterNegMax {
		var oldest K
		var oldestAt time.Time
		for nk, exp := range s.neg {
			if !now.Before(exp) {
				delete(s.neg, nk)
			} else if oldestAt.IsZero() || exp.Before(oldestAt) {
				oldest, oldestAt = nk, exp
			}
		}
		if len(s.neg) >= clutterNegMax {
			delete(s.neg, oldest)
		}
	}
	s.neg[k] = now.Add(ttl)
}

// clutterHTTPOpen requests url, with a byte range when n > 0, and returns
// the body of the expected answer: 200, or 206 for a range (a server that
// ignores Range would send the whole object). The caller closes it. The
// outcome classifies every failure: a missing object is clutterAbsent, a
// network failure or 429/5xx clutterUpstream, and anything else the server
// said clutterUnusable.
func clutterHTTPOpen(ctx context.Context, client srtmHTTPDoer, rawURL, userAgent string, off, n int64) (*http.Response, clutterOutcome, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, clutterUnusable, errors.New("bad URL")
	}
	req.Header.Set("User-Agent", userAgent)
	want := http.StatusOK
	if n > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", off, off+n-1))
		want = http.StatusPartialContent
	}
	resp, err := client.Do(req)
	if err != nil {
		// Unwrap: url.Error text embeds the URL, which may carry credentials.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, clutterUpstream, fmt.Errorf("request failed: %w", err)
	}
	st := resp.StatusCode
	if st == want {
		return resp, clutterLoaded, nil
	}
	io.Copy(io.Discard, io.LimitReader(resp.Body, clutterMaxErrDrain))
	resp.Body.Close()
	switch {
	case st == http.StatusNotFound || st == http.StatusForbidden:
		return nil, clutterAbsent, fmt.Errorf("HTTP %d", st)
	case st == http.StatusTooManyRequests || st >= 500:
		return nil, clutterUpstream, fmt.Errorf("HTTP %d", st)
	}
	return nil, clutterUnusable, fmt.Errorf("HTTP %d, wanted %d", st, want)
}

// clutterHTTPGet reads a whole body of at most max bytes into memory. With
// n > 0 it reads that byte range, which must arrive as exactly n bytes.
func clutterHTTPGet(ctx context.Context, client srtmHTTPDoer, rawURL, userAgent string, off, n, max int64) ([]byte, clutterOutcome, error) {
	resp, outcome, err := clutterHTTPOpen(ctx, client, rawURL, userAgent, off, n)
	if outcome != clutterLoaded {
		return nil, outcome, err
	}
	defer resp.Body.Close()
	if n > 0 {
		max = n
	}
	if resp.ContentLength > max {
		return nil, clutterUnusable, fmt.Errorf("body of %d bytes is over the %d-byte cap", resp.ContentLength, max)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, max+1))
	switch {
	case err != nil && !errors.Is(err, io.ErrUnexpectedEOF):
		return nil, clutterUpstream, fmt.Errorf("reading the body: %w", err)
	case int64(len(body)) > max:
		return nil, clutterUnusable, fmt.Errorf("body is over the %d-byte cap", max)
	case n > 0 && int64(len(body)) != n:
		return nil, clutterUnusable, fmt.Errorf("got %d of %d bytes", len(body), n)
	}
	return body, clutterLoaded, nil
}

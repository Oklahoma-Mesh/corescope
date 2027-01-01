package main

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Places checked against the published file for Tulsa (quadkey 0231121).
var (
	canopyTulsaFile = canopyFileKey{29, 50}
	canopyDowntown  = geoPoint{Lat: 36.1517, Lon: -95.9897} // block 55,12 of its file
	canopyMohawk    = geoPoint{Lat: 36.2290, Lon: -95.8950} // block 57,10
)

func canopyKeyAt(t testing.TB, p geoPoint) canopyBlockKey {
	t.Helper()
	px, py, ok := canopyPixel(p.Lat, p.Lon)
	if !ok {
		t.Fatalf("no pixel for %v", p)
	}
	return canopyBlockOf(px, py)
}

// canopyTestBlock is a block whose pixel (x, y) holds f(x, y).
func canopyTestBlock(f func(x, y int) byte) []byte {
	b := make([]byte, canopyBlockBytes)
	for y := 0; y < canopyBlockPx; y++ {
		for x := 0; x < canopyBlockPx; x++ {
			b[y*canopyBlockPx+x] = f(x, y)
		}
	}
	return b
}

func canopyDeflate(t testing.TB, raw []byte, predictor bool) []byte {
	t.Helper()
	src := raw
	if predictor {
		src = bytes.Clone(raw)
		for row := 0; row < canopyBlockPx; row++ {
			r := src[row*canopyBlockPx:][:canopyBlockPx]
			for i := len(r) - 1; i > 0; i-- {
				r[i] -= r[i-1]
			}
		}
	}
	var z bytes.Buffer
	w := zlib.NewWriter(&z)
	if _, err := w.Write(src); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return z.Bytes()
}

// canopyTestOpts changes one thing about an otherwise valid file.
type canopyTestOpts struct {
	width, compression, blockPx uint32
	bigTIFF, noPredictor        bool
	shiftTiepointM              float64
	indexAt                     uint32         // where the offsets array goes; 0: inside the header
	compressed                  map[int][]byte // block index → bytes stored as they are
}

// canopyTestFile builds a file for f holding blocks (block index → raw
// pixels): the header, padded to canopyHeaderBytes, then the blocks.
func canopyTestFile(t testing.TB, f canopyFileKey, blocks map[int][]byte, o canopyTestOpts) []byte {
	t.Helper()
	le := binary.LittleEndian
	def := func(v, d uint32) uint32 {
		if v == 0 {
			return d
		}
		return v
	}
	pred := uint32(2)
	if o.noPredictor {
		pred = 1
	}
	const dirAt, tags = 8, 11
	tieAt := uint32(dirAt + 2 + 12*tags + 4)
	offsAt := def(o.indexAt, tieAt+48)
	lensAt := offsAt + 4*canopyIndexLen
	out := make([]byte, canopyHeaderBytes)
	copy(out, "II")
	le.PutUint16(out[2:], 42)
	if o.bigTIFF {
		le.PutUint16(out[2:], 43)
	}
	le.PutUint32(out[4:], dirAt)
	le.PutUint16(out[dirAt:], tags)
	entry := 0
	put := func(tag, typ uint16, count, value uint32) {
		e := out[dirAt+2+12*entry:]
		le.PutUint16(e, tag)
		le.PutUint16(e[2:], typ)
		le.PutUint32(e[4:], count)
		if typ == tiffShort && count == 1 {
			le.PutUint16(e[8:], uint16(value))
		} else {
			le.PutUint32(e[8:], value)
		}
		entry++
	}
	put(tiffImageWidth, tiffLong, 1, def(o.width, canopyFilePx))
	put(tiffImageLength, tiffLong, 1, canopyFilePx)
	put(tiffBitsPerSample, tiffShort, 1, 8)
	put(tiffCompression, tiffShort, 1, def(o.compression, tiffDeflate))
	put(tiffSamplesPerPixel, tiffShort, 1, 1)
	put(tiffPredictor, tiffShort, 1, pred)
	put(tiffTileWidth, tiffShort, 1, def(o.blockPx, canopyBlockPx))
	put(tiffTileLength, tiffShort, 1, canopyBlockPx)
	put(tiffTileOffsets, tiffLong, canopyIndexLen, offsAt)
	put(tiffTileByteCounts, tiffLong, canopyIndexLen, lensAt)
	put(tiffModelTiepoint, tiffDouble, 6, tieAt)
	tileM := canopyPixelM * canopyFilePx
	tie := [6]float64{0, 0, 0, -mercatorHalfWorldM + float64(f.x)*tileM + o.shiftTiepointM, mercatorHalfWorldM - float64(f.y)*tileM, 0}
	for i, v := range tie {
		le.PutUint64(out[int(tieAt)+8*i:], math.Float64bits(v))
	}
	stored := make(map[int][]byte, len(blocks)+len(o.compressed))
	for i, raw := range blocks {
		stored[i] = canopyDeflate(t, raw, !o.noPredictor)
	}
	for i, z := range o.compressed {
		stored[i] = z
	}
	for i := 0; i < canopyIndexLen; i++ {
		z, ok := stored[i]
		if !ok || int(lensAt)+4*i+4 > len(out) {
			continue
		}
		le.PutUint32(out[int(offsAt)+4*i:], uint32(len(out)))
		le.PutUint32(out[int(lensAt)+4*i:], uint32(len(z)))
		out = append(out, z...)
	}
	return out
}

// canopyUpstream serves files by name with HTTP ranges, counting requests.
type canopyUpstream struct {
	ts *httptest.Server

	mu     sync.Mutex
	files  map[string][]byte
	ranges []string                                          // "<name> <first>-<last>"
	hook   func(w http.ResponseWriter, r *http.Request) bool // true: handled
}

func (u *canopyUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/"), ".tif")
	u.mu.Lock()
	u.ranges = append(u.ranges, name+" "+strings.TrimPrefix(r.Header.Get("Range"), "bytes="))
	file, hook := u.files[name], u.hook
	u.mu.Unlock()
	if hook != nil && hook(w, r) {
		return
	}
	if file == nil {
		http.NotFound(w, r)
		return
	}
	var first, last int
	if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &first, &last); err != nil || first >= len(file) {
		http.Error(w, "bad range", http.StatusRequestedRangeNotSatisfiable)
		return
	}
	last = min(last, len(file)-1)
	w.Header().Set("Content-Length", strconv.Itoa(last-first+1))
	w.WriteHeader(http.StatusPartialContent)
	w.Write(file[first : last+1])
}

func (u *canopyUpstream) requests() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.ranges)
}

func (u *canopyUpstream) set(name string, file []byte) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.files[name] = file
}

func newCanopyTest(t testing.TB, cacheBlocks int) (*canopySource, *canopyUpstream, *elevClock) {
	t.Helper()
	u := &canopyUpstream{files: make(map[string][]byte)}
	u.ts = httptest.NewServer(u)
	client := newSRTMHTTPClient()
	c := newCanopySource(u.ts.URL, cacheBlocks, client)
	clk := &elevClock{t: time.Unix(1_700_000_000, 0)}
	c.headers.now, c.blocks.now = clk.now, clk.now
	t.Cleanup(func() {
		client.CloseIdleConnections()
		u.ts.Close()
	})
	return c, u, clk
}

// canopyLoad asks for keys, waits for the loads that starts and asks again.
func canopyLoad(t testing.TB, c *canopySource, keys ...canopyBlockKey) clutterSet[canopyBlockKey, []byte] {
	t.Helper()
	set, ok := c.blocks.get(keys, true, nil)
	if !ok {
		t.Fatal("a free get was refused")
	}
	c.blocks.wait(context.Background(), set.loading, 10*time.Second)
	set, _ = c.blocks.get(keys, false, nil)
	return set
}

func TestCanopyGridMatchesThePublishedFiles(t *testing.T) {
	if got := canopyTulsaFile.quadkey(); got != "0231121" {
		t.Fatalf("quadkey = %q, want 0231121", got)
	}
	for _, tc := range []struct {
		p      geoPoint
		bx, by uint16
	}{{canopyDowntown, 55, 12}, {canopyMohawk, 57, 10}} {
		k := canopyKeyAt(t, tc.p)
		if k.file() != canopyTulsaFile || k.bx%canopyFileBlocks != tc.bx || k.by%canopyFileBlocks != tc.by {
			t.Errorf("%v is in %v, want 0231121/%d,%d", tc.p, k, tc.bx, tc.by)
		}
	}
	if (canopyFileKey{0, 0}).quadkey() != "0000000" || (canopyFileKey{127, 127}).quadkey() != "3333333" ||
		(canopyFileKey{1, 0}).quadkey() != "0000001" || (canopyFileKey{0, 1}).quadkey() != "0000002" {
		t.Error("quadkey digits: x is the low bit, y the high bit")
	}
	if math.Abs(canopyPixelM-9.554628535647032) > 1e-9 {
		t.Errorf("pixel size = %v", canopyPixelM)
	}
	for _, p := range []geoPoint{{Lat: 86, Lon: 0}, {Lat: -86, Lon: 0}, {Lat: 0, Lon: 181}, {Lat: math.NaN(), Lon: 0}, {Lat: 0, Lon: math.Inf(1)}} {
		if _, _, ok := canopyPixel(p.Lat, p.Lon); ok {
			t.Errorf("%v has a pixel", p)
		}
	}
	if px, py, ok := canopyPixel(85, 180); !ok || px != canopyWorldPx-1 || py < 0 {
		t.Errorf("the east edge maps to pixel %d,%d ok=%v", px, py, ok)
	}
}

func TestCanopyHeaderRejectsOtherLayouts(t *testing.T) {
	f := canopyTulsaFile
	if _, err := parseCanopyHeader(canopyTestFile(t, f, nil, canopyTestOpts{})[:canopyHeaderBytes], f); err != nil {
		t.Fatalf("valid header: %v", err)
	}
	for name, o := range map[string]canopyTestOpts{
		"other width":       {width: 16384},
		"other block size":  {blockPx: 256},
		"LZW":               {compression: 5},
		"BigTIFF":           {bigTIFF: true},
		"moved 50 m east":   {shiftTiepointM: 50},
		"index past header": {indexAt: canopyHeaderBytes - 100},
	} {
		if idx, err := parseCanopyHeader(canopyTestFile(t, f, nil, o)[:canopyHeaderBytes], f); err == nil {
			t.Errorf("%s: accepted (%d offsets)", name, len(idx.offsets))
		}
	}
	// The same bytes under another file's name are not that file.
	if _, err := parseCanopyHeader(canopyTestFile(t, f, nil, canopyTestOpts{})[:canopyHeaderBytes], canopyFileKey{30, 50}); err == nil {
		t.Error("a header was accepted for the neighbouring file")
	}
	for _, b := range [][]byte{nil, []byte("II*"), bytes.Repeat([]byte{0xff}, 4096), append([]byte("II*\x00\xf0\xff\xff\xff"), make([]byte, 64)...)} {
		if _, err := parseCanopyHeader(b, f); err == nil {
			t.Errorf("accepted %d bytes of garbage", len(b))
		}
	}
}

func TestCanopyBlockDecode(t *testing.T) {
	raw := canopyTestBlock(func(x, y int) byte { return byte((x*7 + y*13) % 40) })
	for _, predictor := range []bool{true, false} {
		got, err := decodeCanopyBlock(canopyDeflate(t, raw, predictor), predictor)
		if err != nil || !bytes.Equal(got, raw) {
			t.Fatalf("predictor=%v: round trip failed: %v", predictor, err)
		}
	}
	z := canopyDeflate(t, raw, true)
	var long bytes.Buffer
	w := zlib.NewWriter(&long)
	w.Write(append(bytes.Clone(raw), 1))
	w.Close()
	var short bytes.Buffer
	w = zlib.NewWriter(&short)
	w.Write(raw[:len(raw)-1])
	w.Close()
	for name, b := range map[string][]byte{
		"truncated": z[:len(z)/2], "one byte long": long.Bytes(), "one byte short": short.Bytes(),
		"not deflate": []byte("not a block"), "empty": nil, "bad checksum": append(bytes.Clone(z[:len(z)-1]), z[len(z)-1]^0xff),
	} {
		if _, err := decodeCanopyBlock(b, true); err == nil {
			t.Errorf("%s block decoded", name)
		}
	}
}

func TestCanopySourceReadsOnlyTheBlocksAsked(t *testing.T) {
	c, u, _ := newCanopyTest(t, 0)
	down, mohawk := canopyKeyAt(t, canopyDowntown), canopyKeyAt(t, canopyMohawk)
	px, py, _ := canopyPixel(canopyMohawk.Lat, canopyMohawk.Lon)
	lx, ly := px%canopyBlockPx, py%canopyBlockPx
	u.set("0231121", canopyTestFile(t, canopyTulsaFile, map[int][]byte{
		down.index(): canopyTestBlock(func(x, y int) byte { return 0 }),
		mohawk.index(): canopyTestBlock(func(x, y int) byte {
			switch {
			case x == lx && y == ly:
				return 17
			case x == lx+1 && y == ly:
				return canopyNoData
			}
			return 3
		}),
	}, canopyTestOpts{}))
	empty := canopyBlockKey{down.bx + 1, down.by} // in the file, not stored

	set := canopyLoad(t, c, down, mohawk, empty)
	if len(set.vals) != 2 || !set.none[empty] || len(set.loading)+len(set.refused) != 0 {
		t.Fatalf("got %d blocks, none=%v, loading=%v, refused=%v", len(set.vals), set.none, set.loading, set.refused)
	}
	// One header and one range per stored block: the unstored block costs nothing.
	if n := u.requests(); n != 3 {
		t.Errorf("%d requests, want 3: %v", n, u.ranges)
	}
	view := canopyBlocks(set.vals)
	if h, ok := view.HeightAt(canopyMohawk.Lat, canopyMohawk.Lon); !ok || h != 17 {
		t.Errorf("Mohawk = %v, %v; want 17", h, ok)
	}
	if h, ok := view.HeightAt(canopyDowntown.Lat, canopyDowntown.Lon); !ok || h != 0 {
		t.Errorf("downtown = %v, %v; want open ground (0, true)", h, ok)
	}
	// One pixel east is marked no data: unknown, not 0 m.
	if h, ok := view.HeightAt(canopyMohawk.Lat, canopyMohawk.Lon+360.0/canopyWorldPx); ok {
		t.Errorf("a no-data pixel reads as %v m", h)
	}
	if _, ok := view.HeightAt(35.0, -95.0); ok {
		t.Error("a block that was not loaded has a height")
	}
	// Cached: asking again downloads nothing.
	canopyLoad(t, c, down, mohawk, empty)
	if n := u.requests(); n != 3 {
		t.Errorf("%d requests after a repeat, want 3", n)
	}
}

func TestCanopySourceSharesOneDownload(t *testing.T) {
	c, u, _ := newCanopyTest(t, 0)
	k := canopyKeyAt(t, canopyDowntown)
	u.set("0231121", canopyTestFile(t, canopyTulsaFile, map[int][]byte{k.index(): canopyTestBlock(func(x, y int) byte { return 5 })}, canopyTestOpts{}))
	gate := make(chan struct{})
	u.hook = func(http.ResponseWriter, *http.Request) bool { <-gate; return false }
	charged := 0
	charge := func(n int) bool { charged += n; return true }
	first, _ := c.blocks.get([]canopyBlockKey{k}, true, charge)
	second, _ := c.blocks.get([]canopyBlockKey{k}, true, charge)
	if len(first.loading) != 1 || len(second.loading) != 1 || charged != 1 {
		t.Fatalf("loading %d then %d, charged %d; want one download charged once", len(first.loading), len(second.loading), charged)
	}
	close(gate)
	if set := canopyLoad(t, c, k); len(set.vals) != 1 {
		t.Fatal("block did not load")
	}
	if n := u.requests(); n != 2 {
		t.Errorf("%d requests, want the header and the block once each", n)
	}
}

func TestCanopySourceChargeRefusalStartsNothing(t *testing.T) {
	c, u, _ := newCanopyTest(t, 0)
	k := canopyKeyAt(t, canopyDowntown)
	set, ok := c.blocks.get([]canopyBlockKey{k}, true, func(int) bool { return false })
	if ok || len(set.loading) != 0 {
		t.Fatalf("ok=%v loading=%v after a refused charge", ok, set.loading)
	}
	time.Sleep(20 * time.Millisecond)
	if n := u.requests(); n != 0 {
		t.Errorf("%d requests after a refused charge", n)
	}
}

func TestCanopySourceBudgetAndEviction(t *testing.T) {
	c, u, clk := newCanopyTest(t, 2)
	c.blocks.budget = srtmBudget{perMinute: 2, perHour: 100}
	base := canopyKeyAt(t, canopyDowntown)
	keys := []canopyBlockKey{base, {base.bx + 1, base.by}, {base.bx + 2, base.by}}
	blocks := map[int][]byte{}
	for i, k := range keys {
		v := byte(i + 1)
		blocks[k.index()] = canopyTestBlock(func(x, y int) byte { return v })
	}
	u.set("0231121", canopyTestFile(t, canopyTulsaFile, blocks, canopyTestOpts{}))

	set, _ := c.blocks.get(keys, true, nil)
	if len(set.loading) != 2 || len(set.refused) != 1 || set.refused[0] != keys[2] {
		t.Fatalf("loading=%v refused=%v; the budget admits two a minute", set.loading, set.refused)
	}
	c.blocks.wait(context.Background(), set.loading, 10*time.Second)
	// Mark the second block used last, whichever download finished first.
	c.blocks.get(keys[:1], false, nil)
	c.blocks.get(keys[1:2], false, nil)
	clk.add(61 * time.Second)
	if set = canopyLoad(t, c, keys[2]); len(set.vals) != 1 {
		t.Fatal("third block did not load after the minute passed")
	}
	// The cache holds two: the first block, least recently used, is gone.
	set, _ = c.blocks.get(keys, false, nil)
	if _, ok := set.vals[keys[0]]; ok || len(set.vals) != 2 {
		t.Errorf("cache of 2 holds %d blocks, first present=%v", len(set.vals), ok)
	}
}

func TestCanopySourceFailures(t *testing.T) {
	k := func(t *testing.T) canopyBlockKey { return canopyKeyAt(t, canopyDowntown) }
	good := func(t *testing.T) []byte {
		return canopyTestFile(t, canopyTulsaFile, map[int][]byte{k(t).index(): canopyTestBlock(func(x, y int) byte { return 9 })}, canopyTestOpts{})
	}

	t.Run("a missing file has no data, and is not asked for again", func(t *testing.T) {
		c, u, _ := newCanopyTest(t, 0)
		if set := canopyLoad(t, c, k(t)); !set.none[k(t)] {
			t.Fatalf("set = %+v, want no data", set)
		}
		n := u.requests()
		canopyLoad(t, c, k(t))
		if u.requests() != n {
			t.Error("asked upstream again for a file it does not have")
		}
	})

	t.Run("a server that ignores Range is not read", func(t *testing.T) {
		c, u, _ := newCanopyTest(t, 0)
		u.set("0231121", good(t))
		u.hook = func(w http.ResponseWriter, r *http.Request) bool {
			w.Header().Set("Content-Length", "11")
			w.WriteHeader(http.StatusOK)
			w.Write([]byte("whole file!"))
			return true
		}
		if set := canopyLoad(t, c, k(t)); !set.none[k(t)] {
			t.Fatalf("set = %+v, want no data", set)
		}
	})

	t.Run("a corrupt block is set aside and retried later", func(t *testing.T) {
		c, u, clk := newCanopyTest(t, 0)
		u.set("0231121", canopyTestFile(t, canopyTulsaFile, nil, canopyTestOpts{compressed: map[int][]byte{k(t).index(): []byte("garbage, not a block")}}))
		if set := canopyLoad(t, c, k(t)); !set.none[k(t)] {
			t.Fatalf("set = %+v, want no data", set)
		}
		u.set("0231121", good(t))
		clk.add(clutterUnusableTTL + time.Second)
		// The index is cached, and it points into the old file: drop it as a
		// restart would.
		c.headers.cache.Remove(canopyTulsaFile)
		if set := canopyLoad(t, c, k(t)); len(set.vals) != 1 {
			t.Fatalf("set = %+v, want the block after the retry time", set)
		}
	})

	t.Run("an unwell server pauses downloads", func(t *testing.T) {
		c, u, clk := newCanopyTest(t, 0)
		u.set("0231121", good(t))
		var fail atomic.Bool
		fail.Store(true)
		u.hook = func(w http.ResponseWriter, r *http.Request) bool {
			if fail.Load() {
				http.Error(w, "slow down", http.StatusServiceUnavailable)
				return true
			}
			return false
		}
		set := canopyLoad(t, c, k(t))
		if len(set.vals) != 0 || set.none[k(t)] {
			t.Fatalf("set = %+v, want neither data nor no-data", set)
		}
		n := u.requests()
		fail.Store(false)
		// Paused: a new request starts nothing.
		set, _ = c.blocks.get([]canopyBlockKey{k(t)}, true, nil)
		if len(set.refused) != 1 || u.requests() != n {
			t.Fatalf("refused=%v, %d new requests during the pause", set.refused, u.requests()-n)
		}
		clk.add(srtmBackoff[0] + time.Second)
		if set := canopyLoad(t, c, k(t)); len(set.vals) != 1 {
			t.Fatalf("set = %+v, want the block once the pause ended", set)
		}
	})
}

// TestCanopyLive reads the published map. It runs only when asked:
// CORESCOPE_CANOPY_LIVE=1 go test -run TestCanopyLive .
func TestCanopyLive(t *testing.T) {
	if os.Getenv("CORESCOPE_CANOPY_LIVE") == "" {
		t.Skip("set CORESCOPE_CANOPY_LIVE=1 to read the published canopy map")
	}
	client := newSRTMHTTPClient()
	defer client.CloseIdleConnections()
	c := newCanopySource("", 0, client)
	runway := geoPoint{Lat: 36.1985, Lon: -95.8881}
	set := canopyLoad(t, c, canopyKeyAt(t, canopyMohawk), canopyKeyAt(t, runway))
	if len(set.vals) != 2 {
		t.Fatalf("loaded %d of 2 blocks: %+v", len(set.vals), set)
	}
	view := canopyBlocks(set.vals)
	if h, ok := view.HeightAt(runway.Lat, runway.Lon); !ok || h != 0 {
		t.Errorf("airport runway = %v m, %v; want open ground", h, ok)
	}
	if h, ok := view.HeightAt(canopyMohawk.Lat, canopyMohawk.Lon); !ok || h < 5 || h > 30 {
		t.Errorf("Mohawk Park woods = %v m, %v; want trees", h, ok)
	}
}

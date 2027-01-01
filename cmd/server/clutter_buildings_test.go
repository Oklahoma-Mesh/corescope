package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"math"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// The first line of the published file for region 023112113, as served.
const buildingRealLine = `{"type": "Feature", "properties": { "height": -1.0, "confidence": -1.0},"geometry": {"type": "Polygon","coordinates": [[[-95.62741145636893, 35.53921987472109], [-95.62731224876204, 35.53921837747481], [-95.62731065740489, 35.53928819539022], [-95.62740986501178, 35.53928969263519], [-95.62741145636893, 35.53921987472109]]]}}`

func buildingKeyAt(t testing.TB, lat, lon float64) buildingRegionKey {
	t.Helper()
	x, y, ok := clutterGridXY(lat, lon)
	if !ok {
		t.Fatalf("no grid position for %v,%v", lat, lon)
	}
	return buildingRegionAt(x, y)
}

// buildingLine is a square footprint of side metres centred on (lat, lon).
func buildingLine(lat, lon, side, heightM float64) string {
	dLat := side / 2 / 111320
	dLon := dLat / math.Cos(lat*math.Pi/180)
	return fmt.Sprintf(`{"type": "Feature", "properties": { "height": %v, "confidence": 0.9},"geometry": {"type": "Polygon","coordinates": [[[%.8f, %.8f], [%.8f, %.8f], [%.8f, %.8f], [%.8f, %.8f], [%.8f, %.8f]]]}}`,
		heightM, lon-dLon, lat-dLat, lon+dLon, lat-dLat, lon+dLon, lat+dLat, lon-dLon, lat+dLat, lon-dLon, lat-dLat)
}

func buildingGzip(t testing.TB, lines ...string) []byte {
	t.Helper()
	var z bytes.Buffer
	w := gzip.NewWriter(&z)
	for _, l := range lines {
		if _, err := w.Write([]byte(l + "\n")); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return z.Bytes()
}

func TestBuildingRegionsShareTheCanopyGrid(t *testing.T) {
	k := buildingKeyAt(t, 35.53921987472109, -95.62741145636893)
	if k.quadkey() != "023112113" {
		t.Errorf("the published file's first building is in %s, want 023112113", k.quadkey())
	}
	down := buildingKeyAt(t, canopyDowntown.Lat, canopyDowntown.Lon)
	if !strings.HasPrefix(down.quadkey(), canopyTulsaFile.quadkey()) {
		t.Errorf("downtown is in building region %s but canopy file %s", down.quadkey(), canopyTulsaFile.quadkey())
	}
	for _, q := range []string{"023112113", "000000000", "333333333", "120120120"} {
		if k, ok := buildingRegionFromQuadkey(q); !ok || k.quadkey() != q {
			t.Errorf("quadkey %s came back as %s (ok=%v)", q, k.quadkey(), ok)
		}
	}
	for _, q := range []string{"", "0231121", "02311211a", "0231121134", "023112114"} {
		if _, ok := buildingRegionFromQuadkey(q); ok {
			t.Errorf("accepted quadkey %q", q)
		}
	}
}

func TestBuildingBounds(t *testing.T) {
	minLon, minLat, maxLon, maxLat, h, ok := buildingBounds([]byte(buildingRealLine))
	if !ok || h != -1 || minLon != -95.62741145636893 || maxLon != -95.62731065740489 || minLat != 35.53921837747481 || maxLat != 35.53928969263519 {
		t.Errorf("real line: %v %v %v %v h=%v ok=%v", minLon, minLat, maxLon, maxLat, h, ok)
	}
	multi := `{"properties":{"confidence":0.5,"height":12.5},"geometry":{"type":"MultiPolygon","coordinates":[[[[1,2],[3,2],[3,4],[1,2]]],[[[10,20],[11,20],[11,21],[10,20]]]]}}`
	minLon, minLat, maxLon, maxLat, h, ok = buildingBounds([]byte(multi))
	if !ok || h != 12.5 || minLon != 1 || minLat != 2 || maxLon != 11 || maxLat != 21 {
		t.Errorf("multipolygon: %v %v %v %v h=%v ok=%v", minLon, minLat, maxLon, maxLat, h, ok)
	}
	if _, _, _, _, h, ok := buildingBounds([]byte(`{"geometry":{"coordinates":[[[1,2],[3,2],[3,4],[1,2]]]}}`)); !ok || h != -1 {
		t.Errorf("no height property: h=%v ok=%v, want -1 and ok", h, ok)
	}
	for name, line := range map[string]string{
		"empty":          ``,
		"no coordinates": `{"type":"Feature","properties":{"height":3}}`,
		"3D positions":   `{"geometry":{"coordinates":[[[1,2,9],[3,2,9],[3,4,9],[1,2,9]]]}}`,
		"a point":        `{"geometry":{"type":"Point","coordinates":[1,2]}}`,
		"two positions":  `{"geometry":{"coordinates":[[[1,2],[3,4]]]}}`,
		"cut short":      `{"geometry":{"coordinates":[[[1,2],[3,2],[3,4`,
		"not numbers":    `{"geometry":{"coordinates":[[["a","b"],[3,2],[3,4],[1,2]]]}}`,
		"an object":      `{"geometry":{"coordinates":{"x":1}}}`,
	} {
		if _, _, _, _, _, ok := buildingBounds([]byte(line)); ok {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestBuildingRegionLookup(t *testing.T) {
	const lat, lon = 36.1517, -95.9897
	key := buildingKeyAt(t, lat, lon)
	b := &buildingBuilder{key: key}
	mPerDegLat := 111320.0
	north := func(m float64) float64 { return lat + m/mPerDegLat }
	add := func(cLat, cLon, side, h float64) bool {
		d := side / 2 / mPerDegLat
		dl := d / math.Cos(cLat*math.Pi/180)
		return b.add(cLon-dl, cLat-d, cLon+dl, cLat+d, h)
	}
	if !add(lat, lon, 40, 12) || !add(lat, lon, 20, 30.04) || !add(north(200), lon, 30, -1) {
		t.Fatal("a building inside the region was refused")
	}
	if add(lat+3, lon, 40, 12) {
		t.Error("a building three degrees away was added to this region")
	}
	if add(lat, lon, 12000, 12) {
		t.Error("a 12 km wide footprint was added")
	}
	if b.add(math.NaN(), lat, lon, lat, 5) {
		t.Error("a footprint with a NaN corner was added")
	}
	v := buildingRegions{regions: map[buildingRegionKey]*buildingRegion{key: b.build()}, defaultM: 5}
	for _, tc := range []struct {
		name     string
		lat, lon float64
		want     float64
	}{
		{"the tower inside the block", lat, lon, 30},
		{"the block around it", north(15), lon, 12},
		{"the street, 40 m north", north(40), lon, 0},
		{"a building without a height", north(200), lon, 5},
	} {
		if h, ok := v.HeightAt(tc.lat, tc.lon); !ok || math.Abs(h-tc.want) > 0.001 {
			t.Errorf("%s: %v m, ok=%v; want %v", tc.name, h, ok, tc.want)
		}
	}
	if _, ok := v.HeightAt(lat+3, lon); ok {
		t.Error("a region that is not loaded has building data")
	}
	empty := buildingRegions{regions: map[buildingRegionKey]*buildingRegion{key: (&buildingBuilder{key: key}).build()}, defaultM: 5}
	if h, ok := empty.HeightAt(lat, lon); !ok || h != 0 {
		t.Errorf("an empty region reads %v, %v; want no building, known", h, ok)
	}
}

// A city region is a few megabytes and a profile's lookups take
// milliseconds: the measured Tulsa regions hold 416,040 buildings.
func TestBuildingRegionSizeAndSpeed(t *testing.T) {
	const lat, lon, n = 36.1517, -95.9897, 420_000
	key := buildingKeyAt(t, lat, lon)
	b := &buildingBuilder{key: key}
	rng := rand.New(rand.NewSource(1))
	for len(b.boxes) < n {
		// Dense: everything within about 20 km of the centre.
		cLat, cLon := lat+(rng.Float64()-0.5)*0.36, lon+(rng.Float64()-0.5)*0.44
		b.add(cLon-0.0001, cLat-0.00008, cLon+0.0001, cLat+0.00008, 3+rng.Float64()*6)
	}
	r := b.build()
	if mb := float64(r.bytes()) / (1 << 20); mb > 10 {
		t.Errorf("%d buildings take %.1f MB, want under 10", n, mb)
	}
	v := buildingRegions{regions: map[buildingRegionKey]*buildingRegion{key: r}, defaultM: 5}
	start := time.Now()
	hits := 0
	const lookups = 100_000 // ten long profiles
	for i := 0; i < lookups; i++ {
		if h, _ := v.HeightAt(lat+(rng.Float64()-0.5)*0.3, lon+(rng.Float64()-0.5)*0.4); h > 0 {
			hits++
		}
	}
	if d := time.Since(start); d > 500*time.Millisecond {
		t.Errorf("%d lookups took %s, want under 500ms", lookups, d)
	}
	if hits == 0 || hits == lookups {
		t.Errorf("%d of %d lookups hit a building", hits, lookups)
	}
}

func TestBuildingIndexParse(t *testing.T) {
	const prefix = "https://data.example/global-buildings/"
	rows := []string{
		"Url,Location,Size,QuadKey,UploadDate", // columns are found by name
		prefix + "a/quadkey=023112111/part-1.csv.gz,UnitedStates,29.5MB,023112111,2026-02-23",
		prefix + "a/quadkey=023112111/part-2.csv.gz,Mexico,74.7KB,023112111,2026-02-23",
		"https://evil.example/global-buildings/x.csv.gz,UnitedStates,1MB,023112113,2026-02-23",
		prefix + "../secret.csv.gz,UnitedStates,1MB,023112113,2026-02-23",
		prefix + "a/x.csv.gz?redirect=1,UnitedStates,1MB,023112113,2026-02-23",
		prefix + "a/short.csv.gz,UnitedStates,1MB,0231121,2026-02-23",
		prefix + "a/odd-size.csv.gz,UnitedStates,lots,023112112,2026-02-23",
	}
	for i := 0; i < buildingMaxFiles+3; i++ {
		rows = append(rows, fmt.Sprintf("%sb/part-%d.csv.gz,UnitedStates,1MB,023112110,2026-02-23", prefix, i))
	}
	idx, err := parseBuildingIndex(strings.NewReader(strings.Join(rows, "\n")), prefix)
	if err != nil {
		t.Fatal(err)
	}
	k := func(q string) buildingRegionKey { k, _ := buildingRegionFromQuadkey(q); return k }
	if f := idx.files[k("023112111")]; len(f) != 2 || f[0].bytes != 29.5*(1<<20) || f[1].bytes != 76492 {
		t.Errorf("023112111: %+v", f)
	}
	if f := idx.files[k("023112113")]; len(f) != 0 {
		t.Errorf("URLs outside the index's directory were kept: %+v", f)
	}
	if f := idx.files[k("023112112")]; len(f) != 1 || f[0].bytes != 0 {
		t.Errorf("a row with an unreadable size: %+v", f)
	}
	if f := idx.files[k("023112110")]; len(f) != buildingMaxFiles {
		t.Errorf("a region keeps %d files, want the cap of %d", len(f), buildingMaxFiles)
	}
	for name, body := range map[string]string{"empty": "", "no such columns": "a,b,c\n1,2,3", "header only": "Location,QuadKey,Url,Size\n"} {
		if _, err := parseBuildingIndex(strings.NewReader(body), prefix); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// buildingUpstream serves an index and region files, counting requests.
type buildingUpstream struct {
	ts *httptest.Server

	mu    sync.Mutex
	files map[string][]byte // path → body
	hits  map[string]int
}

func (u *buildingUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	u.mu.Lock()
	u.hits[r.URL.Path]++
	body, ok := u.files[r.URL.Path]
	u.mu.Unlock()
	if !ok {
		http.NotFound(w, r)
		return
	}
	w.Write(body)
}

func (u *buildingUpstream) hit(path string) int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.hits[path]
}

// newBuildingTest serves regions (quadkey → file body) behind an index.
// sizes overrides the size the index states for a region.
func newBuildingTest(t testing.TB, o buildingSourceOpts, regions map[string][]byte, sizes map[string]string, extraRows ...string) (*buildingSource, *buildingUpstream, *elevClock) {
	t.Helper()
	u := &buildingUpstream{files: make(map[string][]byte), hits: make(map[string]int)}
	u.ts = httptest.NewServer(u)
	rows := []string{"Location,QuadKey,Url,Size,UploadDate"}
	for q, body := range regions {
		path := "/data/quadkey=" + q + "/part.csv.gz"
		u.files[path] = body
		size := sizes[q]
		if size == "" {
			size = fmt.Sprintf("%dB", len(body))
		}
		rows = append(rows, fmt.Sprintf("Test,%s,%s%s,%s,2026-02-23", q, u.ts.URL, path, size))
	}
	rows = append(rows, extraRows...)
	u.files["/data/dataset-links.csv"] = []byte(strings.Join(rows, "\n") + "\n")
	o.IndexURL = u.ts.URL + "/data/dataset-links.csv"
	client := newSRTMHTTPClient()
	s := newBuildingSource(o, client)
	clk := &elevClock{t: time.Unix(1_700_000_000, 0)}
	s.index.now, s.regions.now = clk.now, clk.now
	t.Cleanup(func() {
		client.CloseIdleConnections()
		u.ts.Close()
	})
	return s, u, clk
}

func buildingLoad(t testing.TB, s *buildingSource, keys ...buildingRegionKey) clutterSet[buildingRegionKey, *buildingRegion] {
	t.Helper()
	set, ok := s.regions.get(keys, true, nil)
	if !ok {
		t.Fatal("a free get was refused")
	}
	s.regions.wait(context.Background(), set.loading, 20*time.Second)
	set, _ = s.regions.get(keys, false, nil)
	return set
}

func TestBuildingSourceLoadsARegion(t *testing.T) {
	const lat, lon = 36.1517, -95.9897
	key := buildingKeyAt(t, lat, lon)
	file := buildingGzip(t, buildingLine(lat, lon, 30, 18.5), "not a feature", buildingLine(lat+0.01, lon, 20, -1), "")
	s, u, _ := newBuildingTest(t, buildingSourceOpts{}, map[string][]byte{key.quadkey(): file}, nil)
	unlisted := buildingRegionKey{key.x + 1, key.y}

	set := buildingLoad(t, s, key, unlisted)
	if len(set.vals) != 2 || len(set.none)+len(set.loading)+len(set.refused) != 0 {
		t.Fatalf("set = %+v", set)
	}
	v := buildingRegions{regions: set.vals, defaultM: s.defaultM}
	if h, ok := v.HeightAt(lat, lon); !ok || h != 18.5 {
		t.Errorf("the building reads %v, %v; want 18.5", h, ok)
	}
	if h, ok := v.HeightAt(lat+0.01, lon); !ok || h != defaultBuildingHeightM {
		t.Errorf("a building without a height reads %v, %v; want the default", h, ok)
	}
	if h, ok := v.HeightAt(lat+0.005, lon); !ok || h != 0 {
		t.Errorf("open ground reads %v, %v", h, ok)
	}
	// A region the index does not list has no buildings, and costs no request.
	x := (float64(unlisted.x) + 0.5) * buildingRegionPx
	unlistedLon := x/canopyWorldPx*360 - 180
	if h, ok := v.HeightAt(lat, unlistedLon); !ok || h != 0 {
		t.Errorf("an unlisted region reads %v, %v; want no buildings, known", h, ok)
	}
	if n := u.hit("/data/dataset-links.csv"); n != 1 {
		t.Errorf("the index was fetched %d times", n)
	}
	buildingLoad(t, s, key, unlisted)
	if n := u.hit("/data/quadkey=" + key.quadkey() + "/part.csv.gz"); n != 1 {
		t.Errorf("the region file was fetched %d times", n)
	}
}

func TestBuildingSourceRefusesWhatItShouldNotRead(t *testing.T) {
	const lat, lon = 36.1517, -95.9897
	key := buildingKeyAt(t, lat, lon)
	q := key.quadkey()
	path := "/data/quadkey=" + q + "/part.csv.gz"
	good := buildingGzip(t, buildingLine(lat, lon, 30, 18.5))

	t.Run("a region the index says is over the cap is not downloaded", func(t *testing.T) {
		s, u, _ := newBuildingTest(t, buildingSourceOpts{MaxFileMB: 1}, map[string][]byte{q: good}, map[string]string{q: "170.3MB"})
		if set := buildingLoad(t, s, key); !set.none[key] {
			t.Fatalf("set = %+v, want no data", set)
		}
		if u.hit(path) != 0 {
			t.Error("the file was requested")
		}
	})

	t.Run("a file larger than the index said stops at the cap", func(t *testing.T) {
		rng := rand.New(rand.NewSource(2))
		lines := make([]string, 0, 40_000)
		for i := 0; i < cap(lines); i++ {
			lines = append(lines, buildingLine(lat+(rng.Float64()-0.5)*0.2, lon+(rng.Float64()-0.5)*0.2, 10+rng.Float64()*20, 3+rng.Float64()*9))
		}
		big := buildingGzip(t, lines...)
		if len(big) < 1<<20+1024 {
			t.Fatalf("test file is only %d bytes", len(big))
		}
		s, _, _ := newBuildingTest(t, buildingSourceOpts{MaxFileMB: 1}, map[string][]byte{q: big}, map[string]string{q: "10KB"})
		if set := buildingLoad(t, s, key); !set.none[key] {
			t.Fatalf("set = %+v, want no data", set)
		}
	})

	t.Run("a file from outside the index's directory is never requested", func(t *testing.T) {
		var elsewhere int
		var mu sync.Mutex
		other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			elsewhere++
			mu.Unlock()
			w.Write(good)
		}))
		defer other.Close()
		s, _, _ := newBuildingTest(t, buildingSourceOpts{}, nil, nil, fmt.Sprintf("Test,%s,%s/part.csv.gz,1KB,2026-02-23", q, other.URL), "Test,000000000,ignored,1KB,2026-02-23")
		// The index has no usable row, so it is unusable and the region has no data.
		if set := buildingLoad(t, s, key); len(set.vals) != 0 {
			t.Fatalf("set = %+v, want nothing loaded", set)
		}
		mu.Lock()
		defer mu.Unlock()
		if elsewhere != 0 {
			t.Errorf("%d requests went to a host the index's directory is not on", elsewhere)
		}
	})

	t.Run("a truncated file is not half a region", func(t *testing.T) {
		lines := make([]string, 2000)
		for i := range lines {
			lines[i] = buildingLine(lat+float64(i)*1e-5, lon, 10, 4)
		}
		whole := buildingGzip(t, lines...)
		s, _, _ := newBuildingTest(t, buildingSourceOpts{}, map[string][]byte{q: whole[:len(whole)/2]}, nil)
		if set := buildingLoad(t, s, key); !set.none[key] {
			t.Fatalf("set = %+v, want no data", set)
		}
	})

	t.Run("a file with no footprints is not an empty region", func(t *testing.T) {
		s, _, _ := newBuildingTest(t, buildingSourceOpts{}, map[string][]byte{q: buildingGzip(t, "<html>sorry</html>", "nope")}, nil)
		if set := buildingLoad(t, s, key); !set.none[key] {
			t.Fatalf("set = %+v, want no data", set)
		}
	})
}

func TestBuildingIndexIsRefreshed(t *testing.T) {
	const lat, lon = 36.1517, -95.9897
	key := buildingKeyAt(t, lat, lon)
	s, u, clk := newBuildingTest(t, buildingSourceOpts{}, map[string][]byte{key.quadkey(): buildingGzip(t, buildingLine(lat, lon, 30, 8))}, nil)
	buildingLoad(t, s, key)
	clk.add(buildingIndexTTL + time.Hour)
	other := buildingRegionKey{key.x, key.y + 1}
	buildingLoad(t, s, other)                               // uses the old index one last time, and drops it
	buildingLoad(t, s, buildingRegionKey{key.x, key.y + 2}) // reads a fresh one
	if n := u.hit("/data/dataset-links.csv"); n != 2 {
		t.Errorf("the index was fetched %d times, want 2", n)
	}
}

// TestBuildingsLive loads the published region holding Tulsa. It runs only
// when asked: CORESCOPE_BUILDINGS_LIVE=1 go test -v -run TestBuildingsLive .
func TestBuildingsLive(t *testing.T) {
	if os.Getenv("CORESCOPE_BUILDINGS_LIVE") == "" {
		t.Skip("set CORESCOPE_BUILDINGS_LIVE=1 to download the published building files")
	}
	client := newBuildingHTTPClient()
	defer client.CloseIdleConnections()
	s := newBuildingSource(buildingSourceOpts{}, client)
	key := buildingKeyAt(t, canopyDowntown.Lat, canopyDowntown.Lon)
	start := time.Now()
	set, _ := s.regions.get([]buildingRegionKey{key}, true, nil)
	s.regions.wait(context.Background(), set.loading, 4*time.Minute)
	set, _ = s.regions.get([]buildingRegionKey{key}, false, nil)
	r := set.vals[key]
	if r == nil {
		t.Fatalf("region %s did not load: %+v", key.quadkey(), set)
	}
	t.Logf("region %s: %d buildings, %.1f MB in memory, loaded in %s", key.quadkey(), len(r.boxes), float64(r.bytes())/(1<<20), time.Since(start).Round(time.Millisecond))
	if len(r.boxes) < 100_000 {
		t.Errorf("only %d buildings in the Tulsa region", len(r.boxes))
	}
	v := buildingRegions{regions: set.vals, defaultM: s.defaultM}
	hits, n := 0, 0
	for dLat := -0.02; dLat <= 0.02; dLat += 0.0005 {
		for dLon := -0.02; dLon <= 0.02; dLon += 0.0005 {
			n++
			if h, ok := v.HeightAt(canopyDowntown.Lat+dLat, canopyDowntown.Lon+dLon); ok && h > 0 {
				hits++
			}
		}
	}
	t.Logf("%d of %d points within 2 km of downtown are over a building", hits, n)
	if hits < n/20 || hits > n*9/10 {
		t.Errorf("%d of %d points over a building", hits, n)
	}
	// The Arkansas River channel has no buildings.
	if h, ok := v.HeightAt(36.1200, -95.9880); !ok || h != 0 {
		t.Errorf("the river reads %v m, %v", h, ok)
	}
}

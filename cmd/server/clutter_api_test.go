package main

import (
	"encoding/json"
	"math"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const clutterTestClient = "198.51.100.7:4000"

// clutterTest is the clutter service over test canopy and building
// upstreams, with every point allowed.
type clutterTest struct {
	svc      *clutterService
	canopyUp *canopyUpstream
}

// newClutterTest serves canopy(px, py), by global pixel, for every block the
// path pts needs, and the building lines given, in whatever regions the path
// crosses. A nil canopy stores no block.
func newClutterTest(t testing.TB, pts []geoPoint, canopy func(px, py int) byte, buildingLines []string) *clutterTest {
	t.Helper()
	cs, cu, _ := newCanopyTest(t, 0)
	probe := &clutterService{canopy: cs, buildingsMaxKm: clutterMaxLegKm, allowed: func(geoPoint) bool { return true }}
	// Plan once with a stand-in building source to learn the regions.
	probe.buildings = &buildingSource{}
	_, blocks, regions := probe.plan(pts)
	if canopy != nil {
		files := map[canopyFileKey]map[int][]byte{}
		for _, k := range blocks {
			if files[k.file()] == nil {
				files[k.file()] = map[int][]byte{}
			}
			x0, y0 := int(k.bx)*canopyBlockPx, int(k.by)*canopyBlockPx
			files[k.file()][k.index()] = canopyTestBlock(func(x, y int) byte { return canopy(x0+x, y0+y) })
		}
		for f, b := range files {
			cu.set(f.quadkey(), canopyTestFile(t, f, b, canopyTestOpts{}))
		}
	}
	regionFiles := map[string][]byte{}
	for _, k := range regions {
		lines := buildingLines
		if len(lines) == 0 {
			lines = []string{buildingLine(clutterA.Lat+0.05, clutterA.Lon, 10, 3)} // one building, 5 km off the test paths
		}
		regionFiles[k.quadkey()] = buildingGzip(t, lines...)
	}
	bs, _, _ := newBuildingTest(t, buildingSourceOpts{}, regionFiles, nil)
	return &clutterTest{
		svc: &clutterService{
			canopy: cs, buildings: bs, buildingsMaxKm: defaultClutterBuildingsMaxKm,
			allowed: func(geoPoint) bool { return true }, wait: 10 * time.Second,
		},
		canopyUp: cu,
	}
}

func clutterPts(pts ...geoPoint) string {
	parts := make([]string, 0, 2*len(pts))
	for _, p := range pts {
		parts = append(parts, strconvF(p.Lat), strconvF(p.Lon))
	}
	return strings.Join(parts, ",")
}

func strconvF(v float64) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func (ct *clutterTest) get(t testing.TB, pts ...geoPoint) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/clutter/profile?pts="+clutterPts(pts...), nil)
	req.RemoteAddr = clutterTestClient
	w := httptest.NewRecorder()
	(&Server{clutter: ct.svc}).handleClutterProfile(w, req)
	return w
}

func (ct *clutterTest) legs(t testing.TB, pts ...geoPoint) []ClutterLeg {
	t.Helper()
	w := ct.get(t, pts...)
	if w.Code != http.StatusOK {
		t.Fatalf("HTTP %d: %s", w.Code, w.Body.String())
	}
	var out ClutterProfileResponse
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Legs) != len(pts)-1 {
		t.Fatalf("%d legs for %d points", len(out.Legs), len(pts))
	}
	return out.Legs
}

// A 3 km east-west path through Tulsa: 64 terrain samples, 47 m apart.
var (
	clutterA = geoPoint{Lat: 36.1517, Lon: -96.0060}
	clutterB = geoPoint{Lat: 36.1517, Lon: -95.9727}
	// 40 km east of clutterA: about ten canopy blocks, and past the buildings limit.
	clutterMid = geoPoint{Lat: 36.1517, Lon: clutterA.Lon + 40.0/89.9}
)

func TestClutterProfileFindsNarrowObstacles(t *testing.T) {
	// A line of 14 m trees two pixels wide crossing the path, and one 20 m
	// building on it: both far narrower than the 47 m between terrain
	// samples. Each must be found, and must stay narrow in the answer.
	treeLon, buildingLon := -95.9950, -95.9800
	treePx, _, _ := canopyPixel(clutterA.Lat, treeLon)
	ct := newClutterTest(t, []geoPoint{clutterA, clutterB}, func(px, py int) byte {
		if px == treePx || px == treePx+1 {
			return 14
		}
		return 0
	}, []string{buildingLine(clutterA.Lat, buildingLon, 20, 22.5)})

	leg := ct.legs(t, clutterA, clutterB)[0]
	n := len(legSamplePoints(clutterA, clutterB))
	// 47.6 m between terrain samples: 5 values per interval, 9.5 m apart.
	vals := (n-1)*leg.Sub + 1
	if n != 64 || leg.Sub != 5 || len(leg.CanopyM) != vals || len(leg.BuildingM) != vals || leg.Canopy != "" || leg.Building != "" {
		t.Fatalf("%d terrain samples, sub %d; canopy %d (%q), buildings %d (%q)", n, leg.Sub, len(leg.CanopyM), leg.Canopy, len(leg.BuildingM), leg.Building)
	}
	at := func(lon float64) int {
		return int(math.Round((lon - clutterA.Lon) / (clutterB.Lon - clutterA.Lon) * float64(vals-1)))
	}
	// found counts the values equal to want; each must lie within two
	// values of where the obstacle is, and every other value must be 0.
	found := func(name string, got []float64, want float64, lon float64) int {
		hit := 0
		for i, v := range got {
			switch {
			case v == want && i >= at(lon)-2 && i <= at(lon)+2:
				hit++
			case v != 0:
				t.Errorf("%s[%d] = %v, want 0 (the obstacle is at %d)", name, i, v, at(lon))
			}
		}
		return hit
	}
	// About 15 m of trees and 20 m of building on values 9.5 m apart.
	if hit := found("canopy_m", leg.CanopyM, 14, treeLon); hit < 1 || hit > 3 {
		t.Errorf("the tree line fills %d values around %d, want 1 to 3", hit, at(treeLon))
	}
	if hit := found("building_m", leg.BuildingM, 22.5, buildingLon); hit < 1 || hit > 4 {
		t.Errorf("the building fills %d values around %d, want 1 to 4", hit, at(buildingLon))
	}
}

func TestClutterProfileNoDataIsNotOpenGround(t *testing.T) {
	ct := newClutterTest(t, []geoPoint{clutterA, clutterB}, nil, nil)
	ct.canopyUp.set("0231121", canopyTestFile(t, canopyTulsaFile, nil, canopyTestOpts{})) // a file with no block stored
	w := ct.get(t, clutterA, clutterB)
	var out ClutterProfileResponse
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != http.StatusOK {
		t.Fatalf("HTTP %d %v", w.Code, err)
	}
	leg := out.Legs[0]
	for i, v := range leg.CanopyM {
		if v != -1 {
			t.Fatalf("canopy_m[%d] = %v where the map has no data, want -1", i, v)
		}
	}
	for i, v := range leg.BuildingM {
		if v != 0 {
			t.Fatalf("building_m[%d] = %v in a loaded region without buildings, want 0", i, v)
		}
	}
	// Known-missing data is a final answer.
	if cc := w.Header().Get("Cache-Control"); cc != clutterCacheControl {
		t.Errorf("Cache-Control = %q", cc)
	}
}

func TestClutterProfileLegRules(t *testing.T) {
	far := geoPoint{Lat: 36.1517, Lon: -94.80} // 108 km east
	mid := clutterMid
	ct := newClutterTest(t, []geoPoint{clutterA, clutterB, mid}, func(px, py int) byte { return 3 }, nil)
	outside := geoPoint{Lat: 36.30, Lon: -95.99}
	ct.svc.allowed = func(p geoPoint) bool { return p != outside }

	legs := ct.legs(t, far, clutterA, clutterB, mid, outside)
	if l := legs[0]; l.Canopy != clutterTooLong || l.Building != clutterTooLong || l.CanopyM != nil || l.DistanceKm < 100 {
		t.Errorf("a 108 km leg: %+v", l)
	}
	if l := legs[1]; l.Canopy != "" || l.Building != "" || len(l.CanopyM) == 0 || len(l.BuildingM) == 0 {
		t.Errorf("a 3 km leg: canopy %q (%d), buildings %q (%d)", l.Canopy, len(l.CanopyM), l.Building, len(l.BuildingM))
	}
	if l := legs[2]; l.Canopy != "" || len(l.CanopyM) == 0 || l.Building != clutterTooLong || l.BuildingM != nil {
		t.Errorf("a 37 km leg: canopy %q (%d), buildings %q", l.Canopy, len(l.CanopyM), l.Building)
	}
	if l := legs[3]; l.Canopy != clutterOutOfArea || l.Building != clutterOutOfArea {
		t.Errorf("a leg ending outside the served area: %+v", l)
	}

	ct.svc.buildings = nil
	if l := ct.legs(t, clutterA, clutterB)[0]; l.Building != clutterOff || len(l.CanopyM) == 0 {
		t.Errorf("buildings off: %+v", l)
	}
	ct.svc.canopy = nil
	if l := ct.legs(t, clutterA, clutterB)[0]; l.Building != clutterOff || l.Canopy != clutterOff {
		t.Errorf("both layers off: %+v", l)
	}
	ct.svc.allowed = nil
	if l := ct.legs(t, clutterA, clutterB)[0]; l.Canopy != clutterOutOfArea {
		t.Errorf("no allowed area: %+v", l)
	}
}

func TestClutterProfileTooManyBlocks(t *testing.T) {
	// Fifteen 95 km legs fanning out need far more than one request may load.
	pts := []geoPoint{clutterA}
	for i := 0; i < clutterMaxPoints-1; i++ {
		if i%2 == 0 {
			pts = append(pts, geoPoint{Lat: 36.1517 + 0.05*float64(i), Lon: -94.96})
		} else {
			pts = append(pts, geoPoint{Lat: 36.1517 + 0.05*float64(i), Lon: -96.006})
		}
	}
	svc := &clutterService{canopy: &canopySource{}, allowed: func(geoPoint) bool { return true }}
	legs, blocks, _ := svc.plan(pts)
	if len(blocks) > clutterMaxBlocks {
		t.Fatalf("the plan needs %d blocks, over the cap of %d", len(blocks), clutterMaxBlocks)
	}
	tooMany, planned := 0, 0
	for _, l := range legs {
		switch l.res.Canopy {
		case clutterTooMany:
			tooMany++
		case "":
			planned++
		}
	}
	if tooMany == 0 || planned == 0 {
		t.Errorf("%d legs planned, %d refused as too many; want some of each", planned, tooMany)
	}
}

func TestClutterProfilePollsWhileLoading(t *testing.T) {
	ct := newClutterTest(t, []geoPoint{clutterA, clutterB}, func(px, py int) byte { return 6 }, nil)
	ct.svc.wait = 30 * time.Millisecond
	gate := make(chan struct{})
	ct.canopyUp.hook = func(http.ResponseWriter, *http.Request) bool { <-gate; return false }

	w := ct.get(t, clutterA, clutterB)
	var st PlannerJobStatus
	if err := json.Unmarshal(w.Body.Bytes(), &st); err != nil || w.Code != http.StatusAccepted || st.RetryAfterS != clutterPollAfterS || st.State == "" {
		t.Fatalf("HTTP %d %s (%v), want 202 with a job status", w.Code, w.Body.String(), err)
	}
	if w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Retry-After") == "" {
		t.Errorf("202 headers: %v", w.Header())
	}
	before := ct.canopyUp.requests()
	if w := ct.get(t, clutterA, clutterB); w.Code != http.StatusAccepted {
		t.Fatalf("a poll answered HTTP %d", w.Code)
	}
	if ct.canopyUp.requests() != before {
		t.Error("a poll started another download")
	}
	close(gate)
	ct.svc.wait = 10 * time.Second
	if leg := ct.legs(t, clutterA, clutterB)[0]; len(leg.CanopyM) == 0 || leg.CanopyM[10] != 6 {
		t.Errorf("after the download: %+v", leg)
	}
}

func TestClutterProfileBusyIsNotCached(t *testing.T) {
	ct := newClutterTest(t, []geoPoint{clutterA, clutterB}, func(px, py int) byte { return 6 }, nil)
	var fail atomic.Bool
	fail.Store(true)
	ct.canopyUp.hook = func(w http.ResponseWriter, r *http.Request) bool {
		if fail.Load() {
			http.Error(w, "slow down", http.StatusServiceUnavailable)
			return true
		}
		return false
	}
	w := ct.get(t, clutterA, clutterB)
	var out ClutterProfileResponse
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != http.StatusOK {
		t.Fatalf("HTTP %d %v", w.Code, err)
	}
	if l := out.Legs[0]; l.Canopy != clutterBusy || l.CanopyM != nil || len(l.BuildingM) == 0 {
		t.Errorf("leg = %+v; want canopy busy and buildings answered", l)
	}
	if cc := w.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q for an answer that will change", cc)
	}
}

func TestClutterProfileChargesTheCaller(t *testing.T) {
	ct := newClutterTest(t, []geoPoint{clutterA, clutterMid}, func(px, py int) byte { return 6 }, nil)
	// One download a minute: this path needs more than one canopy block.
	ct.svc.canopyDownloads = &clientLimiter{ipr: &wsLimiter{state: map[string]*wsIPState{}}, rl: newRateLimiter(1, time.Minute)}
	w := ct.get(t, clutterA, clutterMid)
	if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") == "" {
		t.Fatalf("HTTP %d, want 429 with Retry-After", w.Code)
	}
	if n := ct.canopyUp.requests(); n != 0 {
		t.Errorf("%d downloads started for a refused request", n)
	}
	// Someone else loads it; the first caller then pays nothing.
	ct.svc.canopyDownloads = nil
	ct.legs(t, clutterA, clutterMid)
	ct.svc.canopyDownloads = &clientLimiter{ipr: &wsLimiter{state: map[string]*wsIPState{}}, rl: newRateLimiter(1, time.Minute)}
	for i := 0; i < 3; i++ {
		if w := ct.get(t, clutterA, clutterMid); w.Code != http.StatusOK {
			t.Fatalf("request %d for resident data: HTTP %d", i, w.Code)
		}
	}
}

func TestClutterProfileRequestErrors(t *testing.T) {
	get := func(s *Server, query string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		s.handleClutterProfile(w, httptest.NewRequest(http.MethodGet, "/api/clutter/profile"+query, nil))
		return w
	}
	if w := get(&Server{}, "?pts=1,2,3,4"); w.Code != http.StatusNotFound {
		t.Errorf("clutter off: HTTP %d", w.Code)
	}
	on := &Server{clutter: &clutterService{}}
	for _, q := range []string{"", "?pts=", "?pts=1,2", "?pts=1,2,3", "?pts=a,b,c,d", "?pts=91,0,0,0", "?pts=" + strings.Repeat("1,2,", 40) + "1,2", "?pts=1,2,3,4&x=" + strings.Repeat("y", 3000)} {
		if w := get(on, q); w.Code != http.StatusBadRequest {
			t.Errorf("%.40q: HTTP %d, want 400", q, w.Code)
		}
	}
}

// A warm 30 km profile through a city region answers in well under the time
// a viewer would notice: the canopy blocks are resident and the region holds
// 300,000 buildings.
func TestClutterProfileWarmSpeed(t *testing.T) {
	a := geoPoint{Lat: 36.1517, Lon: -96.10}
	b := geoPoint{Lat: 36.1517, Lon: a.Lon + 30.0/89.9}
	rng := rand.New(rand.NewSource(3))
	lines := make([]string, 0, 300_000)
	for len(lines) < cap(lines) {
		lines = append(lines, buildingLine(36.1517+(rng.Float64()-0.5)*0.36, -95.93+(rng.Float64()-0.5)*0.44, 12, 3+rng.Float64()*6))
	}
	ct := newClutterTest(t, []geoPoint{a, b}, func(px, py int) byte { return byte((px/40 + py/40) % 25) }, lines)
	ct.svc.wait = 60 * time.Second
	leg := ct.legs(t, a, b)[0] // loads everything
	if len(leg.CanopyM) == 0 || len(leg.BuildingM) == 0 {
		t.Fatalf("cold request: canopy %q, buildings %q", leg.Canopy, leg.Building)
	}
	best := time.Hour
	for i := 0; i < 5; i++ {
		start := time.Now()
		ct.legs(t, a, b)
		if d := time.Since(start); d < best {
			best = d
		}
	}
	t.Logf("warm 30 km profile: %s (%d values, %d per terrain interval)", best, len(leg.CanopyM), leg.Sub)
	if best > 50*time.Millisecond {
		t.Errorf("a warm 30 km profile took %s, want under 50ms", best)
	}
}

func TestClutterConfig(t *testing.T) {
	yes, no := true, false
	r, warns := (*ClutterConfig)(nil).resolved()
	if len(warns) != 0 || !r.Canopy || !r.Buildings || r.CanopyURL != defaultCanopyURL || r.BuildingsMaxKm != 30 || r.FoliageDbPerM != 0.17 || r.FoliageMaxDb != 26.5 || r.CacheBlocks != defaultCanopyCacheBlocks {
		t.Errorf("defaults: %+v %v", r, warns)
	}
	r, warns = (&ClutterConfig{
		Enabled:       true,
		FoliageDbPerM: 0.2, FoliageMaxDb: 500,
		Canopy:    &ClutterCanopyConfig{Enabled: &no, URL: "file:///etc/passwd", CacheBlocks: 64},
		Buildings: &ClutterBuildingsConfig{Enabled: &yes, IndexURL: "https://mirror.example/b/dataset-links.csv", MaxFileMB: 9999, CacheMB: 16, MaxDistanceKm: 10, DefaultHeightM: -3},
	}).resolved()
	if r.Canopy || !r.Buildings || r.CanopyURL != defaultCanopyURL || r.CacheBlocks != 64 || r.FoliageDbPerM != 0.2 || r.FoliageMaxDb != 26.5 ||
		r.Building.IndexURL != "https://mirror.example/b/dataset-links.csv" || r.Building.MaxFileMB != defaultBuildingMaxFileMB || r.Building.CacheMB != 16 ||
		r.BuildingsMaxKm != 10 || r.Building.DefaultHeightM != defaultBuildingHeightM {
		t.Errorf("resolved: %+v", r)
	}
	if len(warns) != 4 {
		t.Errorf("%d warnings, want one each for foliageMaxDb, canopy.url, buildings.maxFileMB and buildings.defaultHeightM: %v", len(warns), warns)
	}
	for _, bad := range []string{"https://user:pw@host/x", "https://host/x?key=1", "ftp://host/x", "not a url", "https:///x"} {
		if _, w := (&ClutterConfig{Canopy: &ClutterCanopyConfig{URL: bad}}).resolved(); len(w) != 1 {
			t.Errorf("canopy.url %q was accepted", bad)
		}
	}

	los := &LOSConfig{Enabled: true}
	on := &ClutterConfig{Enabled: true}
	if c := clutterClientConfig(&Config{Clutter: on, LOS: los}); c == nil || !c.Canopy || !c.Buildings || len(c.Attribution) != 2 || c.MaxPoints != clutterMaxPoints || c.BuildingsMaxKm != 30 {
		t.Errorf("client config: %+v", c)
	}
	for name, cfg := range map[string]*Config{
		"absent":                  {LOS: los},
		"disabled":                {Clutter: &ClutterConfig{}, LOS: los},
		"no profile view enabled": {Clutter: on},
		"both layers off":         {Clutter: &ClutterConfig{Enabled: true, Canopy: &ClutterCanopyConfig{Enabled: &no}, Buildings: &ClutterBuildingsConfig{Enabled: &no}}, LOS: los},
	} {
		if c := clutterClientConfig(cfg); c != nil {
			t.Errorf("%s: client config %+v, want none", name, c)
		}
		if s := newClutterService(cfg, nil, nil); s != nil {
			t.Errorf("%s: a service was built", name)
		}
	}
	if s := newClutterService(&Config{Clutter: &ClutterConfig{Enabled: true, Buildings: &ClutterBuildingsConfig{Enabled: &no}}, LOS: los}, nil, nil); s == nil || s.canopy == nil || s.buildings != nil {
		t.Errorf("canopy only: %+v", s)
	}
}

package main

// Building heights for path profiles, from Microsoft's Global ML Building
// Footprints (CDLA Permissive 2.0). The data set is published as one or a
// few gzipped files of GeoJSON lines per zoom-9 Web Mercator tile, listed
// in an index (dataset-links.csv):
//
//	Location,QuadKey,Url,Size,UploadDate
//	UnitedStates,023112111,https://.../quadkey=023112111/part-....csv.gz,29.5MB,2026-02-23
//
// and one line per building:
//
//	{"type":"Feature","properties":{"height":3.9,"confidence":0.9},
//	 "geometry":{"type":"Polygon","coordinates":[[[lon,lat],...]]}}
//
// A region file cannot be read in part, so a region loads whole, in the
// background, the first time a path crosses it (tens of megabytes for a
// city). It is streamed: nothing but one line is ever held, and each
// building is kept as the box around its footprint plus its height, about
// 15 bytes, in a grid index. A box overstates a footprint that is not
// square to the grid, which suits a sampled profile: it errs towards
// reporting the building.
//
// Safety: the index names the files, so its URLs are data from the network.
// Only URLs under the index's own directory are ever requested. Region
// files over the size cap are not downloaded, and the region then has no
// building data: never "no buildings".

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	defaultBuildingsIndexURL = "https://minedbuildings.z5.web.core.windows.net/global-buildings/dataset-links.csv"

	buildingRegionZoom  = 9
	buildingRegionPx    = canopyWorldPx >> buildingRegionZoom // 8192 grid pixels per region side
	buildingUnitsPerPx  = 4                                   // box corners are kept to a quarter pixel, about 2.4 m
	buildingRegionUnits = buildingRegionPx * buildingUnitsPerPx
	buildingCellUnits   = 128 // one index cell: 32 pixels, about 300 m
	buildingCells       = buildingRegionUnits / buildingCellUnits
	buildingMaxCellSpan = 16 // a "building" over 5 km wide is not one

	buildingIndexMaxBytes    = 32 << 20
	buildingIndexTTL         = 7 * 24 * time.Hour
	buildingMaxFiles         = 8
	buildingMaxLineBytes     = 4 << 20
	buildingMaxBoxes         = 4_000_000
	buildingFetchTimeout     = 3 * time.Minute
	defaultBuildingMaxFileMB = 96
	defaultBuildingCacheMB   = 48
	defaultBuildingHeightM   = 5.0
)

// buildingRegionKey is a zoom-9 tile: x and y in [0, 511].
type buildingRegionKey struct{ x, y uint16 }

func (k buildingRegionKey) quadkey() string {
	var b [buildingRegionZoom]byte
	for i := 0; i < buildingRegionZoom; i++ {
		bit := uint(buildingRegionZoom - 1 - i)
		b[i] = byte('0' + (k.x>>bit)&1 + 2*((k.y>>bit)&1))
	}
	return string(b[:])
}

func buildingRegionFromQuadkey(q string) (buildingRegionKey, bool) {
	if len(q) != buildingRegionZoom {
		return buildingRegionKey{}, false
	}
	var k buildingRegionKey
	for i := 0; i < len(q); i++ {
		d := q[i] - '0'
		if d > 3 {
			return buildingRegionKey{}, false
		}
		k.x = k.x<<1 | uint16(d&1)
		k.y = k.y<<1 | uint16(d>>1)
	}
	return k, true
}

// buildingRegionAt is the region holding grid position (x, y).
func buildingRegionAt(x, y float64) buildingRegionKey {
	cl := func(v float64) uint16 { return uint16(min(max(int(v)/buildingRegionPx, 0), 1<<buildingRegionZoom-1)) }
	return buildingRegionKey{cl(x), cl(y)}
}

// buildingBox is one building: the box around its footprint, in quarter
// pixels from the region's north-west corner, and its height in
// decimetres (0: the data set has no height for it).
type buildingBox struct {
	x0, y0, x1, y1 uint16
	dm             uint16
}

// buildingRegion is one region's buildings, immutable once built. cellStart
// and cellItems index the boxes by the cells they touch: the boxes of cell
// c are cellItems[cellStart[c]:cellStart[c+1]].
type buildingRegion struct {
	boxes     []buildingBox
	cellStart []uint32
	cellItems []uint32
}

func (r *buildingRegion) bytes() int {
	return 10*len(r.boxes) + 4*len(r.cellStart) + 4*len(r.cellItems) + 64
}

// tallestAt is the tallest building over unit position (ux, uy), in metres;
// a building without a height counts as defaultM. 0 when nothing is there.
func (r *buildingRegion) tallestAt(ux, uy uint16, defaultM float64) float64 {
	if len(r.cellStart) == 0 {
		return 0
	}
	c := int(uy/buildingCellUnits)*buildingCells + int(ux/buildingCellUnits)
	var best float64
	for _, i := range r.cellItems[r.cellStart[c]:r.cellStart[c+1]] {
		b := r.boxes[i]
		if ux < b.x0 || ux > b.x1 || uy < b.y0 || uy > b.y1 {
			continue
		}
		h := defaultM
		if b.dm > 0 {
			h = float64(b.dm) / 10
		}
		best = math.Max(best, h)
	}
	return best
}

// buildingBuilder collects one region's boxes.
type buildingBuilder struct {
	key   buildingRegionKey
	boxes []buildingBox
}

// add records a building by its bounds. ok is false for one that lies
// outside the region or the map, or is implausibly large.
func (b *buildingBuilder) add(minLon, minLat, maxLon, maxLat, heightM float64) bool {
	x0, y0, ok0 := clutterGridXY(maxLat, minLon) // north-west
	x1, y1, ok1 := clutterGridXY(minLat, maxLon) // south-east
	if !ok0 || !ok1 || x1 < x0 || y1 < y0 {
		return false
	}
	ox, oy := float64(b.key.x)*buildingRegionPx, float64(b.key.y)*buildingRegionPx
	unit := func(v, origin float64) (uint16, bool) {
		u := math.Floor((v - origin) * buildingUnitsPerPx)
		return uint16(math.Min(math.Max(u, 0), buildingRegionUnits-1)), u >= 0 && u < buildingRegionUnits
	}
	ux0, in0 := unit(x0, ox)
	uy0, in1 := unit(y0, oy)
	ux1, in2 := unit(x1, ox)
	uy1, in3 := unit(y1, oy)
	// A footprint that straddles the region's edge is cut at it; one wholly
	// outside belongs to another region's file.
	if (!in0 && !in2) || (!in1 && !in3) {
		return false
	}
	if int(ux1/buildingCellUnits)-int(ux0/buildingCellUnits) >= buildingMaxCellSpan ||
		int(uy1/buildingCellUnits)-int(uy0/buildingCellUnits) >= buildingMaxCellSpan {
		return false
	}
	var dm uint16
	if heightM > 0 && !math.IsInf(heightM, 0) {
		dm = uint16(math.Min(math.Max(math.Round(heightM*10), 1), math.MaxUint16))
	}
	b.boxes = append(b.boxes, buildingBox{ux0, uy0, ux1, uy1, dm})
	return true
}

func (b *buildingBuilder) build() *buildingRegion {
	r := &buildingRegion{boxes: b.boxes}
	if len(r.boxes) == 0 {
		return r
	}
	r.cellStart = make([]uint32, buildingCells*buildingCells+1)
	each := func(f func(cell int, box uint32)) {
		for i, bx := range r.boxes {
			for cy := int(bx.y0 / buildingCellUnits); cy <= int(bx.y1/buildingCellUnits); cy++ {
				for cx := int(bx.x0 / buildingCellUnits); cx <= int(bx.x1/buildingCellUnits); cx++ {
					f(cy*buildingCells+cx, uint32(i))
				}
			}
		}
	}
	each(func(cell int, _ uint32) { r.cellStart[cell+1]++ })
	for c := 1; c < len(r.cellStart); c++ {
		r.cellStart[c] += r.cellStart[c-1]
	}
	r.cellItems = make([]uint32, r.cellStart[len(r.cellStart)-1])
	next := make([]uint32, buildingCells*buildingCells)
	copy(next, r.cellStart)
	each(func(cell int, box uint32) {
		r.cellItems[next[cell]] = box
		next[cell]++
	})
	return r
}

// buildingRegions is an immutable set of regions, as a profile needs them.
type buildingRegions struct {
	regions  map[buildingRegionKey]*buildingRegion
	defaultM float64
}

// HeightAt is the height in metres of the tallest building over (lat, lon),
// 0 where there is none. ok is false where building data is not loaded or
// does not exist.
func (v buildingRegions) HeightAt(lat, lon float64) (float64, bool) {
	x, y, ok := clutterGridXY(lat, lon)
	if !ok {
		return 0, false
	}
	k := buildingRegionAt(x, y)
	r := v.regions[k]
	if r == nil {
		return 0, false
	}
	ux := uint16(math.Min(math.Max((x-float64(k.x)*buildingRegionPx)*buildingUnitsPerPx, 0), buildingRegionUnits-1))
	uy := uint16(math.Min(math.Max((y-float64(k.y)*buildingRegionPx)*buildingUnitsPerPx, 0), buildingRegionUnits-1))
	return r.tallestAt(ux, uy, v.defaultM), true
}

// buildingFile is one file of a region, as the index lists it.
type buildingFile struct {
	url   string
	bytes int64 // 0: the index gives no size
}

type buildingIndex struct {
	files    map[buildingRegionKey][]buildingFile
	loadedAt time.Time
}

// parseBuildingIndex reads dataset-links.csv. Rows whose URL is not under
// prefix, or whose quadkey is not a region, are dropped.
func parseBuildingIndex(r io.Reader, prefix string) (*buildingIndex, error) {
	cr := csv.NewReader(r)
	cr.FieldsPerRecord = -1
	cr.ReuseRecord = true
	head, err := cr.Read()
	if err != nil {
		return nil, fmt.Errorf("no header row: %w", err)
	}
	col := map[string]int{"QuadKey": -1, "Url": -1, "Size": -1}
	for i, name := range head {
		if _, ok := col[name]; ok {
			col[name] = i
		}
	}
	qc, uc, sc := col["QuadKey"], col["Url"], col["Size"]
	if qc < 0 || uc < 0 {
		return nil, errors.New("no QuadKey and Url columns")
	}
	idx := &buildingIndex{files: make(map[buildingRegionKey][]buildingFile)}
	for {
		rec, err := cr.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("bad row: %w", err)
		}
		if len(rec) <= max(qc, uc) {
			continue
		}
		k, ok := buildingRegionFromQuadkey(rec[qc])
		if !ok || !buildingURLAllowed(rec[uc], prefix) || len(idx.files[k]) == buildingMaxFiles {
			continue
		}
		f := buildingFile{url: strings.Clone(rec[uc])}
		if sc >= 0 && sc < len(rec) {
			f.bytes = parseBuildingSize(rec[sc])
		}
		idx.files[k] = append(idx.files[k], f)
	}
	if len(idx.files) == 0 {
		return nil, errors.New("no usable rows")
	}
	return idx, nil
}

// buildingURLAllowed accepts only plain URLs below prefix.
func buildingURLAllowed(u, prefix string) bool {
	rest, ok := strings.CutPrefix(u, prefix)
	return ok && rest != "" && !strings.Contains(rest, "..") && !strings.ContainsAny(rest, "?#@\\ \t\r\n")
}

// parseBuildingSize reads the index's sizes ("74.7KB", "29.5MB"); 0 when it
// cannot.
func parseBuildingSize(s string) int64 {
	for _, u := range [...]struct {
		suffix string
		mult   float64
	}{{"KB", 1 << 10}, {"MB", 1 << 20}, {"GB", 1 << 30}, {"B", 1}} {
		if num, ok := strings.CutSuffix(s, u.suffix); ok {
			v, err := strconv.ParseFloat(num, 64)
			if err != nil || !(v >= 0) || v*u.mult > math.MaxInt64/2 {
				return 0
			}
			return int64(v * u.mult)
		}
	}
	return 0
}

// buildingBounds finds a feature line's height and the bounds of its
// coordinates without building a JSON tree: lines are machine-written and
// there are hundreds of thousands per region. ok is false for a line that
// is not a footprint with plain [lon, lat] positions.
func buildingBounds(line []byte) (minLon, minLat, maxLon, maxLat, heightM float64, ok bool) {
	heightM = -1
	if i := bytes.Index(line, []byte(`"height"`)); i >= 0 {
		rest := bytes.TrimLeft(line[i+len(`"height"`):], ": \t")
		end := bytes.IndexAny(rest, ",} \t")
		if end > 0 {
			if v, err := strconv.ParseFloat(string(rest[:end]), 64); err == nil {
				heightM = v
			}
		}
	}
	i := bytes.Index(line, []byte(`"coordinates"`))
	if i < 0 {
		return 0, 0, 0, 0, 0, false
	}
	p := bytes.TrimLeft(line[i+len(`"coordinates"`):], ": \t")
	minLon, minLat = math.Inf(1), math.Inf(1)
	maxLon, maxLat = math.Inf(-1), math.Inf(-1)
	depth, points := 0, 0
	for j := 0; j < len(p); j++ {
		switch c := p[j]; {
		case c == '[':
			depth++
			// A position is a bracket that opens on a number.
			k := j + 1
			for k < len(p) && (p[k] == ' ' || p[k] == '\t') {
				k++
			}
			if k >= len(p) || p[k] == '[' || p[k] == ']' {
				continue
			}
			end := bytes.IndexByte(p[k:], ']')
			if end < 0 {
				return 0, 0, 0, 0, 0, false
			}
			lonS, latS, two := bytes.Cut(p[k:k+end], []byte(","))
			if !two || bytes.IndexByte(latS, ',') >= 0 {
				return 0, 0, 0, 0, 0, false
			}
			lon, err1 := strconv.ParseFloat(string(bytes.TrimSpace(lonS)), 64)
			lat, err2 := strconv.ParseFloat(string(bytes.TrimSpace(latS)), 64)
			if err1 != nil || err2 != nil {
				return 0, 0, 0, 0, 0, false
			}
			minLon, maxLon = math.Min(minLon, lon), math.Max(maxLon, lon)
			minLat, maxLat = math.Min(minLat, lat), math.Max(maxLat, lat)
			points++
			depth--
			j = k + end
		case c == ']':
			depth--
			if depth == 0 {
				return minLon, minLat, maxLon, maxLat, heightM, points >= 3
			}
		case c == ',' || c == ' ' || c == '\t':
		default:
			return 0, 0, 0, 0, 0, false
		}
	}
	return 0, 0, 0, 0, 0, false
}

// buildingSource serves building regions from memory, loading them on demand.
type buildingSource struct {
	indexURL     string
	prefix       string // the index's directory: the only place region files may be
	userAgent    string
	client       srtmHTTPDoer
	maxFileBytes int64
	defaultM     float64
	index        *clutterStore[struct{}, *buildingIndex]
	regions      *clutterStore[buildingRegionKey, *buildingRegion]
}

type buildingSourceOpts struct {
	IndexURL       string
	MaxFileMB      int
	CacheMB        int
	DefaultHeightM float64
}

func newBuildingSource(o buildingSourceOpts, client srtmHTTPDoer) *buildingSource {
	def := func(v, d int) int {
		if v <= 0 {
			return d
		}
		return v
	}
	s := &buildingSource{
		indexURL:     o.IndexURL,
		client:       client,
		maxFileBytes: int64(def(o.MaxFileMB, defaultBuildingMaxFileMB)) << 20,
		defaultM:     o.DefaultHeightM,
		userAgent:    "CoreScope",
	}
	if s.indexURL == "" {
		s.indexURL = defaultBuildingsIndexURL
	}
	if !(s.defaultM > 0) {
		s.defaultM = defaultBuildingHeightM
	}
	if Version != "" {
		s.userAgent += "/" + Version
	}
	s.prefix = s.indexURL[:strings.LastIndexByte(s.indexURL, '/')+1]
	s.index = newClutterStore(clutterStoreOpts[struct{}, *buildingIndex]{
		Name:  "building index",
		Label: func(struct{}) string { return "dataset-links.csv" },
		Fetch: s.fetchIndex, Timeout: buildingFetchTimeout,
		Concurrent: 1, MaxItems: 1, PerMinute: 2, PerHour: 12,
	})
	s.regions = newClutterStore(clutterStoreOpts[buildingRegionKey, *buildingRegion]{
		Name:  "building region",
		Label: buildingRegionKey.quadkey,
		Fetch: s.fetchRegion, Timeout: buildingFetchTimeout,
		Concurrent: 1, MaxItems: 1024, MaxBytes: def(o.CacheMB, defaultBuildingCacheMB) << 20,
		SizeOf:    func(_ buildingRegionKey, r *buildingRegion) int { return r.bytes() },
		PerMinute: 6, PerHour: 40,
	})
	return s
}

func (s *buildingSource) fetchIndex(ctx context.Context, _ struct{}) (*buildingIndex, clutterOutcome, error) {
	resp, outcome, err := clutterHTTPOpen(ctx, s.client, s.indexURL, s.userAgent, 0, 0)
	if outcome != clutterLoaded {
		return nil, outcome, err
	}
	defer resp.Body.Close()
	body := &srtmBody{r: io.LimitReader(resp.Body, buildingIndexMaxBytes)}
	idx, err := parseBuildingIndex(body, s.prefix)
	switch {
	case err != nil && body.err != nil:
		return nil, clutterUpstream, fmt.Errorf("reading the body: %w", body.err)
	case err != nil:
		return nil, clutterUnusable, err
	}
	idx.loadedAt = s.index.now()
	return idx, clutterLoaded, nil
}

func (s *buildingSource) fetchRegion(ctx context.Context, k buildingRegionKey) (*buildingRegion, clutterOutcome, error) {
	idx, has, err := s.index.one(ctx, struct{}{})
	switch {
	case err != nil:
		return nil, clutterUpstream, fmt.Errorf("index: %w", err)
	case !has:
		return nil, clutterUnusable, errors.New("the index is not usable")
	}
	if s.index.now().Sub(idx.loadedAt) > buildingIndexTTL {
		s.index.drop(struct{}{}) // this load still uses it; the next one reads a fresh index
	}
	files := idx.files[k]
	var total int64
	for _, f := range files {
		total += f.bytes
	}
	if total > s.maxFileBytes {
		return nil, clutterAbsent, fmt.Errorf("%d MB of files is over the %d MB cap", total>>20, s.maxFileBytes>>20)
	}
	// A region the index does not list has no buildings: an empty region.
	b := &buildingBuilder{key: k}
	left := s.maxFileBytes
	for _, f := range files {
		n, outcome, err := s.readFile(ctx, f.url, left, b)
		if outcome != clutterLoaded {
			return nil, outcome, err
		}
		left -= n
	}
	if len(files) > 0 && len(b.boxes) == 0 {
		return nil, clutterUnusable, errors.New("no footprint could be read")
	}
	return b.build(), clutterLoaded, nil
}

// countingReader counts the bytes read through it.
type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// readFile streams one gzipped file of feature lines into b and returns the
// compressed bytes it read, at most limit.
func (s *buildingSource) readFile(ctx context.Context, u string, limit int64, b *buildingBuilder) (int64, clutterOutcome, error) {
	resp, outcome, err := clutterHTTPOpen(ctx, s.client, u, s.userAgent, 0, 0)
	if outcome != clutterLoaded {
		return 0, outcome, err
	}
	defer resp.Body.Close()
	if resp.ContentLength > limit {
		return 0, clutterAbsent, fmt.Errorf("file of %d MB is over the cap", resp.ContentLength>>20)
	}
	count := &countingReader{r: io.LimitReader(resp.Body, limit+1)}
	body := &srtmBody{r: count}
	zr, err := gzip.NewReader(body)
	if err != nil {
		if body.err != nil {
			return count.n, clutterUpstream, fmt.Errorf("reading the body: %w", body.err)
		}
		return count.n, clutterUnusable, fmt.Errorf("not a gzip file: %w", err)
	}
	defer zr.Close()
	sc := bufio.NewScanner(zr)
	sc.Buffer(make([]byte, 64<<10), buildingMaxLineBytes)
	for sc.Scan() {
		minLon, minLat, maxLon, maxLat, h, ok := buildingBounds(sc.Bytes())
		if !ok {
			continue
		}
		if len(b.boxes) == buildingMaxBoxes {
			return count.n, clutterAbsent, fmt.Errorf("over %d buildings", buildingMaxBoxes)
		}
		b.add(minLon, minLat, maxLon, maxLat, h)
	}
	switch err := sc.Err(); {
	case count.n > limit:
		return count.n, clutterAbsent, errors.New("file is over the size cap")
	case err != nil && body.err != nil:
		return count.n, clutterUpstream, fmt.Errorf("reading the body: %w", body.err)
	case err != nil:
		return count.n, clutterUnusable, fmt.Errorf("bad file: %w", err)
	}
	return count.n, clutterLoaded, nil
}

// newBuildingHTTPClient is the tile client with room for a region file: the
// same no-proxy, no-redirect transport, and a total time of
// buildingFetchTimeout.
func newBuildingHTTPClient() *http.Client {
	c := newSRTMHTTPClient()
	c.Timeout = buildingFetchTimeout
	return c
}

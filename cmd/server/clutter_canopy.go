package main

// Tree canopy heights for path profiles, read from the 10 m global canopy
// height map (Meta and WRI, "CHM v2, 95th percentile"). The map is published
// as cloud-optimised GeoTIFFs, one per zoom-7 Web Mercator tile:
//
//	<base>/<quadkey>.tif   32768 x 32768 pixels of 9.55 m, one byte per pixel
//	                       (metres, 255 = no data), in 512 x 512 blocks,
//	                       DEFLATE with horizontal differencing.
//
// A file is hundreds of megabytes, so nothing reads one whole. The first
// canopyHeaderBytes hold the block index (one cached header per file); after
// that each block a path crosses is one HTTP range request of well under
// canopyMaxBlockBytes. Every pixel of the map lies on one global grid
// (canopyWorldPx across), so a position maps to a file, a block and a pixel
// with integer arithmetic only, and file names are built from clamped
// integers.
//
// Only this layout is read. A file with another one (other block size,
// compression, BigTIFF) is reported unusable and has no canopy data: never a
// height of 0, which would read as open ground.

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"time"
)

const (
	defaultCanopyURL = "https://dataforgood-fb-data.s3.amazonaws.com/forests/v2/global/dinov3_global_chm_v2_ml3_10m_p95/chm"

	canopyFileZoom   = 7
	canopyBlockPx    = 512
	canopyFileBlocks = 64                                  // blocks per file side
	canopyFilePx     = canopyBlockPx * canopyFileBlocks    // 32768
	canopyWorldPx    = canopyFilePx << canopyFileZoom      // 4,194,304 pixels around the world
	canopyBlockBytes = canopyBlockPx * canopyBlockPx       // 262,144: one resident block
	canopyIndexLen   = canopyFileBlocks * canopyFileBlocks // blocks per file
	canopyNoData     = 255

	canopyHeaderBytes   = 256 << 10
	canopyMaxBlockBytes = 1 << 20 // compressed; DEFLATE cannot grow a block past a few hundred bytes
	canopyFetchTimeout  = 20 * time.Second
	canopyMaxLatitude   = 85.0 // Web Mercator's usable range, with margin
	mercatorHalfWorldM  = 20037508.342789244
	canopyPixelM        = 2 * mercatorHalfWorldM / canopyWorldPx // 9.554628535647032

	defaultCanopyCacheBlocks = 192 // about 50 MB
	canopyHeaderCache        = 32  // 32 KB each
)

// canopyFileKey is a zoom-7 tile: x and y in [0, 127].
type canopyFileKey struct{ x, y uint8 }

// quadkey is the file's name, e.g. 0231121 for the tile holding Tulsa.
func (f canopyFileKey) quadkey() string {
	var b [canopyFileZoom]byte
	for i := 0; i < canopyFileZoom; i++ {
		bit := uint(canopyFileZoom - 1 - i)
		b[i] = '0' + (f.x>>bit)&1 + 2*((f.y>>bit)&1)
	}
	return string(b[:])
}

// canopyBlockKey is a block on the global grid: bx and by in [0, 8191].
type canopyBlockKey struct{ bx, by uint16 }

func (k canopyBlockKey) file() canopyFileKey {
	return canopyFileKey{uint8(k.bx / canopyFileBlocks), uint8(k.by / canopyFileBlocks)}
}

// index is the block's position in its file's block index (row-major).
func (k canopyBlockKey) index() int {
	return int(k.by%canopyFileBlocks)*canopyFileBlocks + int(k.bx%canopyFileBlocks)
}

func (k canopyBlockKey) String() string {
	return fmt.Sprintf("%s/%d,%d", k.file().quadkey(), k.bx%canopyFileBlocks, k.by%canopyFileBlocks)
}

// clutterGridXY is (lat, lon) on the global pixel grid the canopy map is
// drawn on, as fractional pixels from the north-west corner: the grid both
// clutter layers index by. ok is false outside the map (beyond ±85°
// latitude, or NaN/Inf).
func clutterGridXY(lat, lon float64) (x, y float64, ok bool) {
	if !(lat >= -canopyMaxLatitude && lat <= canopyMaxLatitude && lon >= -180 && lon <= 180) {
		return 0, 0, false
	}
	s := math.Sin(lat * math.Pi / 180)
	x = (lon + 180) / 360 * canopyWorldPx
	y = (0.5 - math.Log((1+s)/(1-s))/(4*math.Pi)) * canopyWorldPx
	return x, y, true
}

// canopyPixel is the global pixel holding (lat, lon).
func canopyPixel(lat, lon float64) (px, py int, ok bool) {
	x, y, ok := clutterGridXY(lat, lon)
	if !ok {
		return 0, 0, false
	}
	return min(max(int(x), 0), canopyWorldPx-1), min(max(int(y), 0), canopyWorldPx-1), true
}

func canopyBlockOf(px, py int) canopyBlockKey {
	return canopyBlockKey{uint16(px / canopyBlockPx), uint16(py / canopyBlockPx)}
}

// canopyIndex is one file's block index: where each block's compressed
// bytes are. A block of length 0 is not stored (no data).
type canopyIndex struct {
	offsets, lengths []uint32
	predictor        bool
}

// canopyBlocks is an immutable set of decoded blocks, as a profile needs
// them. A nil block has no data.
type canopyBlocks map[canopyBlockKey][]byte

// HeightAt is the canopy height in metres at (lat, lon). ok is false where
// the map has no data, or the block was not loaded.
func (v canopyBlocks) HeightAt(lat, lon float64) (float64, bool) {
	px, py, ok := canopyPixel(lat, lon)
	if !ok {
		return 0, false
	}
	b := v[canopyBlockOf(px, py)]
	if b == nil {
		return 0, false
	}
	h := b[(py%canopyBlockPx)*canopyBlockPx+px%canopyBlockPx]
	if h == canopyNoData {
		return 0, false
	}
	return float64(h), true
}

// canopySource serves canopy blocks from memory, loading them on demand.
type canopySource struct {
	baseURL   string
	userAgent string
	client    srtmHTTPDoer
	headers   *clutterStore[canopyFileKey, *canopyIndex]
	blocks    *clutterStore[canopyBlockKey, []byte]
}

func newCanopySource(baseURL string, cacheBlocks int, client srtmHTTPDoer) *canopySource {
	base := strings.TrimRight(baseURL, "/")
	if base == "" {
		base = defaultCanopyURL
	}
	if cacheBlocks <= 0 {
		cacheBlocks = defaultCanopyCacheBlocks
	}
	ua := "CoreScope"
	if Version != "" {
		ua += "/" + Version
	}
	c := &canopySource{baseURL: base, userAgent: ua, client: client}
	c.headers = newClutterStore(clutterStoreOpts[canopyFileKey, *canopyIndex]{
		Name:  "canopy index",
		Label: canopyFileKey.quadkey,
		Fetch: c.fetchHeader, Timeout: canopyFetchTimeout,
		Concurrent: 2, MaxItems: canopyHeaderCache, PerMinute: 12, PerHour: 120,
	})
	c.blocks = newClutterStore(clutterStoreOpts[canopyBlockKey, []byte]{
		Name:  "canopy block",
		Label: canopyBlockKey.String,
		Fetch: c.fetchBlock, Timeout: canopyFetchTimeout,
		Concurrent: 4, MaxItems: cacheBlocks, PerMinute: 240, PerHour: 2400,
	})
	return c
}

// fileURL is built from the configured base and clamped integers only.
func (c *canopySource) fileURL(f canopyFileKey) string {
	return c.baseURL + "/" + f.quadkey() + ".tif"
}

func (c *canopySource) fetchHeader(ctx context.Context, f canopyFileKey) (*canopyIndex, clutterOutcome, error) {
	// A file shorter than the header answers with fewer bytes and is reported
	// unusable: real files are hundreds of megabytes.
	body, outcome, err := clutterHTTPGet(ctx, c.client, c.fileURL(f), c.userAgent, 0, canopyHeaderBytes, 0)
	if outcome != clutterLoaded {
		return nil, outcome, err
	}
	idx, err := parseCanopyHeader(body, f)
	if err != nil {
		return nil, clutterUnusable, err
	}
	return idx, clutterLoaded, nil
}

func (c *canopySource) fetchBlock(ctx context.Context, k canopyBlockKey) ([]byte, clutterOutcome, error) {
	idx, has, err := c.headers.one(ctx, k.file())
	switch {
	case err != nil:
		// The index is the one thing every block of the file waits on.
		return nil, clutterUpstream, fmt.Errorf("file index: %w", err)
	case !has:
		// Retried as soon as the index itself is.
		return nil, clutterUnusable, errors.New("its file has no usable index")
	}
	off, n := idx.offsets[k.index()], idx.lengths[k.index()]
	if n == 0 {
		return nil, clutterAbsent, errors.New("block not stored")
	}
	if n > canopyMaxBlockBytes {
		return nil, clutterUnusable, fmt.Errorf("block of %d bytes is over the %d-byte cap", n, canopyMaxBlockBytes)
	}
	body, outcome, err := clutterHTTPGet(ctx, c.client, c.fileURL(k.file()), c.userAgent, int64(off), int64(n), 0)
	if outcome != clutterLoaded {
		return nil, outcome, err
	}
	block, err := decodeCanopyBlock(body, idx.predictor)
	if err != nil {
		return nil, clutterUnusable, err
	}
	return block, clutterLoaded, nil
}

// decodeCanopyBlock inflates one block to exactly canopyBlockBytes and
// undoes the horizontal differencing. One byte more or less fails it.
func decodeCanopyBlock(z []byte, predictor bool) ([]byte, error) {
	zr, err := zlib.NewReader(bytes.NewReader(z))
	if err != nil {
		return nil, fmt.Errorf("not a DEFLATE block: %w", err)
	}
	defer zr.Close()
	block := make([]byte, canopyBlockBytes)
	if _, err := io.ReadFull(zr, block); err != nil {
		return nil, fmt.Errorf("block shorter than %d bytes: %w", canopyBlockBytes, err)
	}
	var extra [1]byte
	switch _, err := io.ReadFull(zr, extra[:]); {
	case err == nil:
		return nil, fmt.Errorf("block longer than %d bytes", canopyBlockBytes)
	case err != io.EOF:
		return nil, fmt.Errorf("block trailer: %w", err)
	}
	if predictor {
		for row := 0; row < canopyBlockPx; row++ {
			r := block[row*canopyBlockPx:][:canopyBlockPx]
			for i := 1; i < len(r); i++ {
				r[i] += r[i-1]
			}
		}
	}
	return block, nil
}

// TIFF tags the header must carry, and the values this reader accepts.
const (
	tiffImageWidth      = 256
	tiffImageLength     = 257
	tiffBitsPerSample   = 258
	tiffCompression     = 259
	tiffSamplesPerPixel = 277
	tiffPredictor       = 317
	tiffTileWidth       = 322
	tiffTileLength      = 323
	tiffTileOffsets     = 324
	tiffTileByteCounts  = 325
	tiffModelTiepoint   = 33922

	tiffShort, tiffLong, tiffDouble = 3, 4, 12
	tiffDeflate, tiffDeflateOld     = 8, 32946
)

type tiffEntry struct {
	typ   uint16
	count uint32
	value uint32 // the value itself when it fits in four bytes, else its offset
	at    int    // where the four value bytes sit in the header
}

// parseCanopyHeader reads the first image directory of a classic
// little-endian TIFF and checks that it is the layout this reader knows,
// placed where file f belongs on the global grid.
func parseCanopyHeader(b []byte, f canopyFileKey) (*canopyIndex, error) {
	le := binary.LittleEndian
	if len(b) < 8 || string(b[:2]) != "II" || le.Uint16(b[2:]) != 42 {
		return nil, errors.New("not a little-endian classic TIFF")
	}
	dir := int(le.Uint32(b[4:]))
	if dir < 8 || dir+2 > len(b) {
		return nil, errors.New("image directory outside the header")
	}
	n := int(le.Uint16(b[dir:]))
	if dir+2+12*n > len(b) {
		return nil, errors.New("image directory outside the header")
	}
	tags := make(map[uint16]tiffEntry, n)
	for i := 0; i < n; i++ {
		e := b[dir+2+12*i:]
		tags[le.Uint16(e)] = tiffEntry{typ: le.Uint16(e[2:]), count: le.Uint32(e[4:]), value: le.Uint32(e[8:]), at: dir + 2 + 12*i + 8}
	}
	// scalar reads a one-value SHORT or LONG tag; def stands in for an absent one.
	scalar := func(tag uint16, def uint32) (uint32, bool) {
		e, ok := tags[tag]
		switch {
		case !ok:
			return def, true
		case e.count != 1:
			return 0, false
		case e.typ == tiffShort:
			return uint32(le.Uint16(b[e.at:])), true
		case e.typ == tiffLong:
			return e.value, true
		}
		return 0, false
	}
	for _, want := range [...]struct {
		tag  uint16
		def  uint32
		a, b uint32 // accepted values
		name string
	}{
		{tiffImageWidth, 0, canopyFilePx, canopyFilePx, "width"},
		{tiffImageLength, 0, canopyFilePx, canopyFilePx, "height"},
		{tiffBitsPerSample, 1, 8, 8, "bits per sample"},
		{tiffSamplesPerPixel, 1, 1, 1, "samples per pixel"},
		{tiffCompression, 1, tiffDeflate, tiffDeflateOld, "compression"},
		{tiffPredictor, 1, 1, 2, "predictor"},
		{tiffTileWidth, 0, canopyBlockPx, canopyBlockPx, "block width"},
		{tiffTileLength, 0, canopyBlockPx, canopyBlockPx, "block height"},
	} {
		if v, ok := scalar(want.tag, want.def); !ok || (v != want.a && v != want.b) {
			return nil, fmt.Errorf("unexpected %s", want.name)
		}
	}
	pred, _ := scalar(tiffPredictor, 1)
	idx := &canopyIndex{predictor: pred == 2}
	var err error
	if idx.offsets, err = tiffLongs(b, tags[tiffTileOffsets]); err != nil {
		return nil, fmt.Errorf("block offsets: %w", err)
	}
	if idx.lengths, err = tiffLongs(b, tags[tiffTileByteCounts]); err != nil {
		return nil, fmt.Errorf("block lengths: %w", err)
	}
	// The file must sit where its name says: its north-west corner pixel is
	// tied to that corner of tile f.
	tp := tags[tiffModelTiepoint]
	if tp.typ != tiffDouble || tp.count != 6 || int(tp.value)+48 > len(b) {
		return nil, errors.New("no georeference")
	}
	var tie [6]float64
	for i := range tie {
		tie[i] = math.Float64frombits(le.Uint64(b[int(tp.value)+8*i:]))
	}
	tileM := canopyPixelM * canopyFilePx
	wantX := -mercatorHalfWorldM + float64(f.x)*tileM
	wantY := mercatorHalfWorldM - float64(f.y)*tileM
	if tie[0] != 0 || tie[1] != 0 || !(math.Abs(tie[3]-wantX) < 1) || !(math.Abs(tie[4]-wantY) < 1) {
		return nil, errors.New("georeference does not match the file's name")
	}
	return idx, nil
}

// tiffLongs reads a block index: canopyIndexLen LONG values inside the header.
func tiffLongs(b []byte, e tiffEntry) ([]uint32, error) {
	if e.typ != tiffLong || e.count != canopyIndexLen {
		return nil, errors.New("not one 32-bit value per block")
	}
	if uint64(e.value)+4*canopyIndexLen > uint64(len(b)) {
		return nil, errors.New("outside the header")
	}
	out := make([]uint32, canopyIndexLen)
	for i := range out {
		out[i] = binary.LittleEndian.Uint32(b[int(e.value)+4*i:])
	}
	return out, nil
}

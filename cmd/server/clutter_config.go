package main

// The "clutter" block in config.json: tree canopy and buildings on the path
// profiles of route line-of-sight and the planner. OPT-IN, and it needs one
// of those two enabled: it adds to their profiles and serves nothing alone.

import (
	"log"
	"net/url"
	"time"
)

const (
	// ITU-R P.833-10, Table 1, 949 MHz in mixed forest: the loss through
	// woodland grows by defaultFoliageDbPerM a metre and levels off at
	// defaultFoliageMaxDb. The browser applies them; viewers see "about".
	defaultFoliageDbPerM = 0.17
	defaultFoliageMaxDb  = 26.5

	defaultClutterBuildingsMaxKm = 30.0

	// Per-client download budgets (clientLimiter): a burst that lets any one
	// request load in one go, a refill, and an hourly cap, each below the
	// global budget of its source.
	clutterClientBlocksPerMin   = 60
	clutterClientBlocksPerHour  = 1200
	clutterClientRegionsPerMin  = 2
	clutterClientRegionsPerHour = 20

	canopyAttribution   = "Tree canopy height: Meta and World Resources Institute, High Resolution Canopy Height Maps"
	buildingAttribution = "Building footprints and heights: Microsoft Global ML Building Footprints (CDLA Permissive 2.0)"
)

type ClutterConfig struct {
	Enabled   bool                    `json:"enabled"`
	Canopy    *ClutterCanopyConfig    `json:"canopy,omitempty"`
	Buildings *ClutterBuildingsConfig `json:"buildings,omitempty"`
	// The foliage loss model the profile views apply (dB per metre of path
	// through canopy, and the most it adds up to).
	FoliageDbPerM float64 `json:"foliageDbPerM,omitempty"`
	FoliageMaxDb  float64 `json:"foliageMaxDb,omitempty"`
}

// ClutterCanopyConfig: the canopy layer is on unless enabled is false.
type ClutterCanopyConfig struct {
	Enabled     *bool  `json:"enabled,omitempty"`
	URL         string `json:"url,omitempty"`         // directory of <quadkey>.tif files
	CacheBlocks int    `json:"cacheBlocks,omitempty"` // resident blocks, 262 KB each
}

// ClutterBuildingsConfig: the buildings layer is on unless enabled is false.
type ClutterBuildingsConfig struct {
	Enabled        *bool   `json:"enabled,omitempty"`
	IndexURL       string  `json:"indexUrl,omitempty"`       // dataset-links.csv; region files must sit below its directory
	MaxFileMB      int     `json:"maxFileMB,omitempty"`      // regions with more compressed data are skipped
	CacheMB        int     `json:"cacheMB,omitempty"`        // resident regions
	MaxDistanceKm  float64 `json:"maxDistanceKm,omitempty"`  // longer legs get no buildings
	DefaultHeightM float64 `json:"defaultHeightM,omitempty"` // for a building the data set has no height for
}

func (c *ClutterConfig) enabled() bool { return c != nil && c.Enabled }

// clutterResolved is the config with defaults applied.
type clutterResolved struct {
	Canopy, Buildings bool
	CanopyURL         string
	CacheBlocks       int
	Building          buildingSourceOpts
	BuildingsMaxKm    float64
	FoliageDbPerM     float64
	FoliageMaxDb      float64
}

// resolved applies defaults; a value out of range falls back to its default
// with a warning (logged once at startup by the caller).
func (c *ClutterConfig) resolved() (clutterResolved, []string) {
	out := clutterResolved{
		Canopy: true, Buildings: true,
		CanopyURL:      defaultCanopyURL,
		CacheBlocks:    defaultCanopyCacheBlocks,
		Building:       buildingSourceOpts{IndexURL: defaultBuildingsIndexURL, MaxFileMB: defaultBuildingMaxFileMB, CacheMB: defaultBuildingCacheMB, DefaultHeightM: defaultBuildingHeightM},
		BuildingsMaxKm: defaultClutterBuildingsMaxKm,
		FoliageDbPerM:  defaultFoliageDbPerM,
		FoliageMaxDb:   defaultFoliageMaxDb,
	}
	if c == nil {
		return out, nil
	}
	var warns []string
	num := func(name string, v, lo, hi float64, dst *float64) {
		switch {
		case v == 0:
		case v >= lo && v <= hi:
			*dst = v
		default:
			warns = append(warns, "clutter."+name+" is out of range; using the default")
		}
	}
	count := func(name string, v, lo, hi int, dst *int) {
		f := float64(*dst)
		num(name, float64(v), float64(lo), float64(hi), &f)
		*dst = int(f)
	}
	link := func(name, v string, dst *string) {
		if v == "" {
			return
		}
		u, err := url.Parse(v)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
			warns = append(warns, "clutter."+name+" must be an http(s) URL without a query or credentials; using the default")
			return
		}
		*dst = v
	}
	num("foliageDbPerM", c.FoliageDbPerM, 0.01, 2, &out.FoliageDbPerM)
	num("foliageMaxDb", c.FoliageMaxDb, 1, 80, &out.FoliageMaxDb)
	if cc := c.Canopy; cc != nil {
		out.Canopy = cc.Enabled == nil || *cc.Enabled
		link("canopy.url", cc.URL, &out.CanopyURL)
		count("canopy.cacheBlocks", cc.CacheBlocks, 16, 4000, &out.CacheBlocks)
	}
	if bc := c.Buildings; bc != nil {
		out.Buildings = bc.Enabled == nil || *bc.Enabled
		link("buildings.indexUrl", bc.IndexURL, &out.Building.IndexURL)
		count("buildings.maxFileMB", bc.MaxFileMB, 1, 512, &out.Building.MaxFileMB)
		count("buildings.cacheMB", bc.CacheMB, 8, 1024, &out.Building.CacheMB)
		num("buildings.maxDistanceKm", bc.MaxDistanceKm, 1, clutterMaxLegKm, &out.BuildingsMaxKm)
		num("buildings.defaultHeightM", bc.DefaultHeightM, 1, 50, &out.Building.DefaultHeightM)
	}
	return out, warns
}

// ClutterClientConfig is /api/config/client "clutter"; present only when
// the feature serves at least one layer.
type ClutterClientConfig struct {
	Canopy         bool     `json:"canopy"`
	Buildings      bool     `json:"buildings"`
	MaxPoints      int      `json:"maxPoints"`
	MaxLegKm       float64  `json:"maxLegKm"`
	BuildingsMaxKm float64  `json:"buildingsMaxKm"`
	FoliageDbPerM  float64  `json:"foliageDbPerM"`
	FoliageMaxDb   float64  `json:"foliageMaxDb"`
	Attribution    []string `json:"attribution"`
}

// clutterActive reports whether cfg serves clutter: enabled, with a layer
// on, and with a profile view (route LOS or the planner) to show it in.
func clutterActive(cfg *Config) (clutterResolved, bool) {
	r, _ := cfg.Clutter.resolved()
	on := cfg.Clutter.enabled() && (r.Canopy || r.Buildings) && (cfg.LOS.enabled() || cfg.Planner.enabled())
	return r, on
}

func clutterClientConfig(cfg *Config) *ClutterClientConfig {
	r, on := clutterActive(cfg)
	if !on {
		return nil
	}
	out := &ClutterClientConfig{
		Canopy: r.Canopy, Buildings: r.Buildings,
		MaxPoints: clutterMaxPoints, MaxLegKm: clutterMaxLegKm, BuildingsMaxKm: r.BuildingsMaxKm,
		FoliageDbPerM: r.FoliageDbPerM, FoliageMaxDb: r.FoliageMaxDb,
	}
	if r.Canopy {
		out.Attribution = append(out.Attribution, canopyAttribution)
	}
	if r.Buildings {
		out.Attribution = append(out.Attribution, buildingAttribution)
	}
	return out
}

// newClutterService builds the service, or nil when clutter is off. elev and
// planner are the profile services it adds to (either may be nil): a point
// may end a clutter leg where one of them would serve its terrain.
func newClutterService(cfg *Config, elev *elevationService, planner *plannerService) *clutterService {
	if !cfg.Clutter.enabled() {
		return nil
	}
	r, warns := cfg.Clutter.resolved()
	for _, w := range warns {
		log.Printf("[clutter] %s", w)
	}
	if _, on := clutterActive(cfg); !on {
		log.Printf("[clutter] enabled but not served: it needs los.enabled or planner.enabled, and a layer left on")
		return nil
	}
	s := &clutterService{
		buildingsMaxKm: r.BuildingsMaxKm,
		wait:           clutterWait,
		allowed: func(pt geoPoint) bool {
			if planner != nil && planner.knownSet().near(pt) {
				return true
			}
			return elev != nil && elev.known(elevKey(pt))
		},
	}
	limiter := func(burst, perMin, perHour int, what string) *clientLimiter {
		return &clientLimiter{
			ipr: &wsLimiter{state: map[string]*wsIPState{},
				trustedProxies: parseCIDRList(cfg.WSTrustedProxies(), "webSocket.trustedProxies")},
			rl:  newCappedRateLimiter(burst, perMin, time.Minute, perHour, time.Hour),
			tag: "clutter", what: what,
		}
	}
	if r.Canopy {
		s.canopy = newCanopySource(r.CanopyURL, r.CacheBlocks, newSRTMHTTPClient())
		s.canopyDownloads = limiter(clutterMaxBlocks, clutterClientBlocksPerMin, clutterClientBlocksPerHour, "canopy download")
		log.Printf("[clutter] tree canopy from %s: cache %d blocks (%d MB), up to %d blocks a request",
			terrainTileHost(r.CanopyURL), r.CacheBlocks, r.CacheBlocks*canopyBlockBytes>>20, clutterMaxBlocks)
	}
	if r.Buildings {
		s.buildings = newBuildingSource(r.Building, newBuildingHTTPClient())
		s.buildingDownloads = limiter(clutterMaxRegions, clutterClientRegionsPerMin, clutterClientRegionsPerHour, "building download")
		log.Printf("[clutter] buildings from %s: cache %d MB, regions over %d MB skipped, legs up to %.0f km, %.0f m where no height is known",
			terrainTileHost(r.Building.IndexURL), r.Building.CacheMB, r.Building.MaxFileMB, r.BuildingsMaxKm, r.Building.DefaultHeightM)
	}
	return s
}

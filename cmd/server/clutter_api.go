package main

// GET /api/clutter/profile: what stands on the ground along the legs of a
// path, for the profile views of route line-of-sight and the planner to
// draw over the terrain they already have.
//
//	pts   flat comma list of 2..clutterMaxPoints points (lat,lon,lat,lon…),
//	      the same list the terrain profile of the path was asked with
//
// 200: {"legs":[{"distance_km":…, "sub":…, "canopy_m":[…], "building_m":[…]}]}
// with legs[i] running from point i to point i+1. The arrays are finer than
// the leg's terrain profile (legSamplePoints): "sub" values per terrain
// sample interval, evenly spaced from end to end, so a leg of n terrain
// samples has (n-1)*sub+1 values, about 10 m apart, and value j*sub stands
// on terrain sample j. Each is the tallest tree canopy, or building, in
// metres above ground over the stretch of path it stands for (checked at
// clutterChecks positions). -1 means no data there, never "nothing there".
// A single tree therefore stays about 10 m wide instead of filling a 90 m
// terrain sample, which is what the loss estimate through foliage needs.
//
// A leg without an array says why in "canopy" / "building": "off" (layer
// disabled), "too_long", "out_of_area" (an endpoint is not where this server
// serves terrain profiles either), "too_many" (the request spans more data
// than one request may load) or "busy" (the data could not be loaded now:
// ask again later).
//
// 202 with a planner job status while data is still downloading; the client
// polls, as it does for terrain. 429 when the caller's download budget is
// spent. The terrain endpoints are not touched: a server with clutter off
// answers them byte for byte as before.

import (
	"context"
	"math"
	"net/http"
	"time"
)

const (
	clutterMaxPoints  = losMaxPoints
	clutterMaxLegKm   = 100.0
	clutterMaxBlocks  = 192 // canopy blocks one request may need: a 100 km leg crosses about 40
	clutterMaxRegions = 8   // building regions one request may need
	clutterStepM      = 10.0
	clutterMaxSub     = 24 // values per terrain sample interval, at most
	clutterChecks     = 3  // positions checked per value: the canopy map's pixels are under 10 m
	clutterWait       = 4 * time.Second
	clutterPollAfterS = 2

	clutterCacheControl = "public, max-age=86400"

	clutterOff       = "off"
	clutterTooLong   = "too_long"
	clutterOutOfArea = "out_of_area"
	clutterTooMany   = "too_many"
	clutterBusy      = "busy"
)

// ClutterProfileResponse is the /api/clutter/profile body.
type ClutterProfileResponse struct {
	Legs []ClutterLeg `json:"legs"`
}

// ClutterLeg is one leg's clutter: Sub values per interval of its terrain.
type ClutterLeg struct {
	DistanceKm float64   `json:"distance_km"`
	Sub        int       `json:"sub,omitempty"`
	CanopyM    []float64 `json:"canopy_m,omitempty"`
	BuildingM  []float64 `json:"building_m,omitempty"`
	Canopy     string    `json:"canopy,omitempty"`   // why canopy_m is absent
	Building   string    `json:"building,omitempty"` // why building_m is absent
}

// clutterService serves /api/clutter/profile. Either source may be nil (that
// layer is off).
type clutterService struct {
	canopy         *canopySource
	buildings      *buildingSource
	buildingsMaxKm float64
	// allowed reports whether a point may end a leg: where this server
	// would serve a terrain profile. Nil allows nothing.
	allowed func(geoPoint) bool
	// wait is the longest a request waits for downloads before 202.
	wait time.Duration
	// Per-client download budgets: one token per canopy block, or building
	// region, a request starts. Nil disables one.
	canopyDownloads, buildingDownloads *clientLimiter
}

func (s *Server) handleClutterProfile(w http.ResponseWriter, r *http.Request) {
	if s.clutter == nil {
		writeError(w, http.StatusNotFound, "clutter disabled")
		return
	}
	if len(r.URL.RawQuery) > elevMaxRawQuery {
		writeError(w, http.StatusBadRequest, "pts too long")
		return
	}
	pts, msg := parseElevationPts(r.URL.Query().Get("pts"))
	if msg != "" {
		writeError(w, http.StatusBadRequest, msg)
		return
	}
	s.clutter.serve(w, r, pts)
}

// clutterLegPlan is one leg's checks: sub values per terrain sample
// interval, and fine, the positions checked (clutterChecks per value).
type clutterLegPlan struct {
	res     ClutterLeg
	samples int
	sub     int
	fine    []geoPoint
	blocks  []canopyBlockKey
	regions []buildingRegionKey
}

// values is the length of the leg's arrays.
func (l *clutterLegPlan) values() int { return (l.samples-1)*l.sub + 1 }

// span is the range of fine positions value j stands for: half a value
// spacing either side of it.
func (l *clutterLegPlan) span(j int) (from, to int) {
	return max(j*clutterChecks-clutterChecks/2, 0), min(j*clutterChecks+clutterChecks/2, len(l.fine)-1)
}

// plan decides what each leg needs and collects the distinct canopy blocks
// and building regions of the request, first seen first.
func (c *clutterService) plan(pts []geoPoint) ([]clutterLegPlan, []canopyBlockKey, []buildingRegionKey) {
	legs := make([]clutterLegPlan, len(pts)-1)
	seenB := map[canopyBlockKey]bool{}
	seenR := map[buildingRegionKey]bool{}
	var blocks []canopyBlockKey
	var regions []buildingRegionKey
	for i := range legs {
		l := &legs[i]
		a, b := pts[i], pts[i+1]
		d := geoDistKm(a, b)
		l.res.DistanceKm = losRound(d, 1000)
		set := func(why string) { l.res.Canopy, l.res.Building = why, why }
		switch {
		case d > clutterMaxLegKm:
			set(clutterTooLong)
			continue
		case c.allowed == nil || !c.allowed(a) || !c.allowed(b):
			set(clutterOutOfArea)
			continue
		}
		l.samples = len(legSamplePoints(a, b))
		stepM := d * 1000 / float64(max(l.samples-1, 1))
		l.sub = min(max(int(math.Ceil(stepM/clutterStepM)), 1), clutterMaxSub)
		l.fine = greatCircleSamples(a, b, (l.values()-1)*clutterChecks+1)

		switch {
		case c.canopy == nil:
			l.res.Canopy = clutterOff
		default:
			var fresh []canopyBlockKey
			local := map[canopyBlockKey]bool{}
			for _, p := range l.fine {
				px, py, ok := canopyPixel(p.Lat, p.Lon)
				if !ok {
					continue
				}
				k := canopyBlockOf(px, py)
				if !local[k] {
					local[k] = true
					l.blocks = append(l.blocks, k)
					if !seenB[k] {
						fresh = append(fresh, k)
					}
				}
			}
			if len(blocks)+len(fresh) > clutterMaxBlocks {
				l.res.Canopy, l.blocks = clutterTooMany, nil
				break
			}
			for _, k := range fresh {
				seenB[k] = true
			}
			blocks = append(blocks, fresh...)
		}

		switch {
		case c.buildings == nil:
			l.res.Building = clutterOff
		case d > c.buildingsMaxKm:
			l.res.Building = clutterTooLong
		default:
			var fresh []buildingRegionKey
			local := map[buildingRegionKey]bool{}
			for _, p := range l.fine {
				x, y, ok := clutterGridXY(p.Lat, p.Lon)
				if !ok {
					continue
				}
				k := buildingRegionAt(x, y)
				if !local[k] {
					local[k] = true
					l.regions = append(l.regions, k)
					if !seenR[k] {
						fresh = append(fresh, k)
					}
				}
			}
			if len(regions)+len(fresh) > clutterMaxRegions {
				l.res.Building, l.regions = clutterTooMany, nil
				break
			}
			for _, k := range fresh {
				seenR[k] = true
			}
			regions = append(regions, fresh...)
		}
	}
	return legs, blocks, regions
}

// serve answers a validated request: 200 once everything it needs is in
// memory or known to be unavailable, 202 while downloads run. The caller is
// charged for the downloads the request starts, all or nothing per layer;
// what is resident or already downloading costs nothing, so polling is free.
func (c *clutterService) serve(w http.ResponseWriter, r *http.Request, pts []geoPoint) {
	legs, blocks, regions := c.plan(pts)
	var retry time.Duration
	charge := func(lim *clientLimiter) func(int) bool {
		return func(starts int) bool {
			var ok bool
			ok, retry = lim.takeN(r, starts)
			return ok
		}
	}
	var bset clutterSet[canopyBlockKey, []byte]
	var rset clutterSet[buildingRegionKey, *buildingRegion]
	ok := true
	if len(blocks) > 0 {
		bset, ok = c.canopy.blocks.get(blocks, true, charge(c.canopyDownloads))
	}
	if ok && len(regions) > 0 {
		rset, ok = c.buildings.regions.get(regions, true, charge(c.buildingDownloads))
	}
	if !ok {
		writeRateLimited(w, retry)
		return
	}
	if len(bset.loading)+len(rset.loading) > 0 {
		ctx, cancel := context.WithTimeout(r.Context(), c.wait)
		if len(bset.loading) > 0 {
			c.canopy.blocks.wait(ctx, bset.loading, c.wait)
		}
		if len(rset.loading) > 0 {
			c.buildings.regions.wait(ctx, rset.loading, c.wait)
		}
		cancel()
		// Look again without starting anything: what is neither resident,
		// known missing nor still downloading has failed, or was over budget.
		if len(blocks) > 0 {
			bset, _ = c.canopy.blocks.get(blocks, false, nil)
		}
		if len(regions) > 0 {
			rset, _ = c.buildings.regions.get(regions, false, nil)
		}
		if pending := len(bset.loading) + len(rset.loading); pending > 0 {
			total := len(blocks) + len(regions)
			writePlannerStatus(w, PlannerJobStatus{
				State:       plannerStateNames[plannerStateTerrain],
				Progress:    math.Round(float64(total-pending)/float64(total)*100) / 100,
				RetryAfterS: clutterPollAfterS,
			})
			return
		}
	}
	failedB := make(map[canopyBlockKey]bool, len(bset.refused))
	for _, k := range bset.refused {
		failedB[k] = true
	}
	failedR := make(map[buildingRegionKey]bool, len(rset.refused))
	for _, k := range rset.refused {
		failedR[k] = true
	}
	canopy := canopyBlocks(bset.vals)
	var defaultM float64
	if c.buildings != nil {
		defaultM = c.buildings.defaultM
	}
	built := buildingRegions{regions: rset.vals, defaultM: defaultM}

	out := ClutterProfileResponse{Legs: make([]ClutterLeg, len(legs))}
	cc := clutterCacheControl
	for i := range legs {
		l := &legs[i]
		if l.res.Canopy == "" {
			if clutterAnyIn(l.blocks, failedB) {
				l.res.Canopy = clutterBusy
			} else {
				l.res.CanopyM = l.tallest(canopy.HeightAt, 1)
			}
		}
		if l.res.Building == "" {
			if clutterAnyIn(l.regions, failedR) {
				l.res.Building = clutterBusy
			} else {
				l.res.BuildingM = l.tallest(built.HeightAt, 10)
			}
		}
		if l.res.CanopyM != nil || l.res.BuildingM != nil {
			l.res.Sub = l.sub
		}
		if l.res.Canopy == clutterBusy || l.res.Building == clutterBusy {
			cc = "no-store"
		}
		out.Legs[i] = l.res
	}
	w.Header().Set("Cache-Control", cc)
	writeJSON(w, out)
}

func clutterAnyIn[K comparable](keys []K, set map[K]bool) bool {
	for _, k := range keys {
		if set[k] {
			return true
		}
	}
	return false
}

// tallest is, for each value of the leg, the greatest height over the
// stretch it stands for, rounded to 1/scale metres; -1 where no position of
// the stretch has data.
func (l *clutterLegPlan) tallest(heightAt func(lat, lon float64) (float64, bool), scale float64) []float64 {
	out := make([]float64, l.values())
	for i := range out {
		best := -1.0
		from, to := l.span(i)
		for _, p := range l.fine[from : to+1] {
			if h, ok := heightAt(p.Lat, p.Lon); ok && h > best {
				best = h
			}
		}
		if best > 0 {
			best = math.Round(best*scale) / scale
		}
		out[i] = best
	}
	return out
}

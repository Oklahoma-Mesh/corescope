package main

import (
	"encoding/json"
	"log"
	"reflect"
	"time"

	"github.com/meshcore-analyzer/geofilter"
	"github.com/meshcore-analyzer/store/dialect"
	"github.com/meshcore-analyzer/store/handoff"
)

// NodePassesGeoFilter returns true if the node should be kept.
// Nodes with no GPS coordinates are always allowed.
func NodePassesGeoFilter(lat, lon *float64, gf *GeoFilterConfig) bool {
	if gf == nil {
		return true
	}
	if lat == nil || lon == nil {
		return true
	}
	return geofilter.PassesFilter(*lat, *lon, gf)
}

// geoFilterRefresh is how soon a geo_filter an admin saves reaches ingest.
const geoFilterRefresh = 60 * time.Second

// savedGeoFilter is a geo_filter saved in the settings table; gf nil means
// the admin removed the filter.
type savedGeoFilter struct{ gf *GeoFilterConfig }

// GeoFilter is the filter in force: the one saved in the database
// (Postgres, M3), else configured, the one from config.json.
func (s *Store) GeoFilter(configured *GeoFilterConfig) *GeoFilterConfig {
	if saved := s.savedGeoFilter.Load(); saved != nil {
		return saved.gf
	}
	return configured
}

// RefreshGeoFilter loads the geo_filter saved in the settings table.
// Reports whether the filter in force changed; a no-op on SQLite, where the
// server saves it into config.json.
func (s *Store) RefreshGeoFilter() (bool, error) {
	if s.dialect != dialect.Postgres {
		return false, nil
	}
	raw, ok, err := handoff.Setting(s.db, handoff.SettingGeoFilter)
	if err != nil || !ok {
		return false, err
	}
	var gf *GeoFilterConfig
	if err := json.Unmarshal(raw, &gf); err != nil {
		return false, err
	}
	if old := s.savedGeoFilter.Load(); old != nil && reflect.DeepEqual(old.gf, gf) {
		return false, nil
	}
	s.savedGeoFilter.Store(&savedGeoFilter{gf: gf})
	return true, nil
}

// refreshGeoFilterLoop polls the saved geo_filter forever.
func (s *Store) refreshGeoFilterLoop() {
	t := time.NewTicker(geoFilterRefresh)
	defer t.Stop()
	for range t.C {
		if changed, err := s.RefreshGeoFilter(); err != nil {
			log.Printf("[geofilter] reading the saved filter: %v", err)
		} else if changed {
			log.Printf("[geofilter] applying the filter saved by an admin")
		}
	}
}

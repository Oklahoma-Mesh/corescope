package main

import (
	"encoding/json"
	"log"
	"net/http"
	"reflect"
	"time"

	"github.com/meshcore-analyzer/store/handoff"
)

// pruneStatusFromDB is handlePruneGeoFilterStatus on Postgres, answered from
// prune_requests with the same responses as the file queue.
func (s *Server) pruneStatusFromDB(w http.ResponseWriter, id string) {
	res, pending, err := handoff.PruneStatus(s.db.conn, id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "status read failed")
		return
	}
	switch {
	case res != nil:
		writeJSON(w, newPruneDone(res.ID, res.RequestedAt, res.CompletedAt, res.Deleted, res.Error))
	case pending:
		writeJSON(w, pruneStatusPending{RequestID: id, Status: "pending"})
	default:
		writeError(w, http.StatusNotFound, "unknown request id")
	}
}

// pruneStatusPending and pruneStatusDone are the status responses of a
// geo-prune request, from either queue.
type pruneStatusPending struct {
	RequestID string `json:"requestId"`
	Status    string `json:"status"`
}

type pruneStatusDone struct {
	RequestID   string    `json:"requestId"`
	Status      string    `json:"status"` // "done" or "error"
	Deleted     int64     `json:"deleted"`
	RequestedAt time.Time `json:"requestedAt"`
	CompletedAt time.Time `json:"completedAt"`
	Error       string    `json:"error"`
}

func newPruneDone(id string, requested, completed time.Time, deleted int64, errText string) pruneStatusDone {
	status := "done"
	if errText != "" {
		status = "error"
	}
	return pruneStatusDone{RequestID: id, Status: status, Deleted: deleted, RequestedAt: requested, CompletedAt: completed, Error: errText}
}

// geoFilterRefreshInterval is how soon a geo_filter saved through another
// server pod takes effect here.
const geoFilterRefreshInterval = 30 * time.Second

// loadGeoFilterSetting applies the saved geo_filter setting, if any, over
// the one from config.json. Reports whether it changed the filter.
func (s *Server) loadGeoFilterSetting() (bool, error) {
	raw, ok, err := handoff.Setting(s.db.conn, handoff.SettingGeoFilter)
	if err != nil || !ok {
		return false, err
	}
	var gf *GeoFilterConfig
	if err := json.Unmarshal(raw, &gf); err != nil {
		return false, err
	}
	if reflect.DeepEqual(gf, s.getGeoFilter()) {
		return false, nil
	}
	s.setGeoFilter(gf)
	return true, nil
}

// watchGeoFilterSetting keeps the geo_filter in step with the setting,
// which any server pod may save, until stop closes.
func (s *Server) watchGeoFilterSetting(stop <-chan struct{}) {
	t := time.NewTicker(geoFilterRefreshInterval)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			if changed, err := s.loadGeoFilterSetting(); err != nil {
				log.Printf("[geofilter] reading the saved filter: %v", err)
			} else if changed {
				log.Printf("[geofilter] applied the filter saved by another server")
			}
		}
	}
}

package main

import (
	"testing"
	"time"
)

// A frame the decoder rejected is corrupted, and so is its path: a flipped
// path-length byte (seen live: 0x36 instead of 0x06) turns the advert's key
// and signature into "hops", leaving a payload "too short for advert". Hops
// that happen to match a unique prefix must not make that node heard.
func TestUndecodableFrameIsNoEvidence(t *testing.T) {
	at := time.Date(2026, 11, 28, 12, 16, 34, 0, time.UTC)
	for _, c := range []struct {
		name, decoded string
		evidence      bool
	}{
		{"too short advert", `{"type":"ADVERT","raw":"a674","error":"too short for advert"}`, false},
		{"too short group text", `{"type":"GRP_TXT","error":"too short"}`, false},
		{"escaped error key", `{"type":"ADVERT","error":"too short for advert"}`, false},
		{"decoded advert", `{"type":"ADVERT","pubKey":"` + chA + `"}`, true},
		{"empty error is no failure", `{"type":"GRP_TXT","error":""}`, true},
		{"error inside message text", `{"type":"GRP_TXT","text":"\"error\" here"}`, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, pm := chStore(), chPM()
			tx := chTx(1, 1, PayloadADVERT, 1, at)
			obs := chObservation(tx, chC)
			tx.DecodedJSON = c.decoded
			if got := tx.decodeFailed(); got == c.evidence {
				t.Fatalf("decodeFailed = %v", got)
			}
			s.indexResolvedPathHops(tx, []string{chC}, map[string]bool{}, pm, obs)
			if heard := s.certainHeard[chC] != ""; heard != c.evidence {
				t.Errorf("relay hop heard = %v; want %v", heard, c.evidence)
			}
			if got := certainFor(tx, chC, pm); got != c.evidence {
				t.Errorf("certainFor = %v; want %v", got, c.evidence)
			}
			if !c.evidence {
				assertCertainRelay(t, s, chC, "")
			}
		})
	}
}

// A frame the ingestor flagged as length-damaged decoded without an error,
// but its path/payload boundary moved, so its hops are payload bytes. A tail
// copy is the opposite: a wrong payload on a path it really travelled.
func TestLengthDamagedFrameIsNoEvidence(t *testing.T) {
	at := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name, decoded string
		evidence      bool
	}{
		{"length damaged", `{"type":"GRP_TXT","channelHash":21,"damaged":"length"}`, false},
		{"escaped key", `{"type":"GRP_TXT","\u0064amaged":"length"}`, false},
		{"tail copy", `{"type":"TXT_MSG","damaged":"tail","damagedOf":"916637052777b950"}`, true},
		{"not flagged", `{"type":"GRP_TXT","channelHash":21}`, true},
		{"flag inside message text", `{"type":"CHAN","text":"\"damaged\":\"length\""}`, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, pm := chStore(), chPM()
			tx := chTx(1, 1, PayloadGRP_TXT, 1, at)
			obs := chObservation(tx, chC)
			tx.DecodedJSON = c.decoded
			if got := tx.lengthDamaged(); got == c.evidence {
				t.Fatalf("lengthDamaged = %v", got)
			}
			if got := tx.noEvidence(); got == c.evidence {
				t.Fatalf("noEvidence = %v", got)
			}
			s.indexResolvedPathHops(tx, []string{chC}, map[string]bool{}, pm, obs)
			if heard := s.certainHeard[chC] != ""; heard != c.evidence {
				t.Errorf("relay hop heard = %v; want %v", heard, c.evidence)
			}
			if got := certainFor(tx, chC, pm); got != c.evidence {
				t.Errorf("certainFor = %v; want %v", got, c.evidence)
			}
		})
	}
}

package main

import (
	"fmt"
	"testing"
	"time"
)

func TestImpossiblePayloadLen(t *testing.T) {
	for _, c := range []struct {
		name string
		pt   int
		n    int
		want bool
	}{
		{"TXT_MSG one block", PayloadTXT_MSG, 20, false},
		{"TXT_MSG two blocks", PayloadTXT_MSG, 36, false},
		{"TXT_MSG one byte over", PayloadTXT_MSG, 21, true},
		{"TXT_MSG one byte under", PayloadTXT_MSG, 35, true},
		{"TXT_MSG prefix only", PayloadTXT_MSG, 4, true},
		{"REQ", PayloadREQ, 20, false},
		{"REQ off", PayloadREQ, 22, true},
		{"RESPONSE", PayloadRESPONSE, 52, false},
		{"PATH", PayloadPATH, 20, false},
		{"PATH off", PayloadPATH, 19, true},
		{"GRP_TXT one block", PayloadGRP_TXT, 19, false},
		{"GRP_TXT max", PayloadGRP_TXT, 179, false},
		{"GRP_TXT datagram length", PayloadGRP_TXT, 20, true},
		{"GRP_TXT empty", PayloadGRP_TXT, 3, true},
		{"GRP_DATA", PayloadGRP_DATA, 35, false},
		{"GRP_DATA off", PayloadGRP_DATA, 34, true},
		{"ANON_REQ one block", PayloadANON_REQ, 51, false},
		{"ANON_REQ off", PayloadANON_REQ, 52, true},
		{"ANON_REQ prefix only", PayloadANON_REQ, 35, true},
		{"undefined type 12", 12, 20, true},
		{"undefined type 13", 13, 4, true},
		{"undefined type 14", 14, 0, true},
		// Types whose length follows no block rule are never flagged.
		{"ACK 4", PayloadACK, 4, false},
		{"ACK 5", PayloadACK, 5, false},
		{"ACK 6", PayloadACK, 6, false},
		{"ADVERT", PayloadADVERT, 117, false},
		{"TRACE", PayloadTRACE, 13, false},
		{"MULTIPART", PayloadMULTIPART, 7, false},
		{"CONTROL", PayloadCONTROL, 10, false},
		{"RAW_CUSTOM", PayloadRAW_CUSTOM, 21, false},
	} {
		if got := impossiblePayloadLen(c.pt, c.n); got != c.want {
			t.Errorf("%s: impossiblePayloadLen(%d, %d) = %v; want %v", c.name, c.pt, c.n, got, c.want)
		}
	}
}

// Frames captured on a live mesh: each damaged one beside the intact original
// it was relayed from. In the damaged frame the first bytes were overwritten,
// path_len included, so payload bytes read as hops.
var lengthDamagedFrames = []struct{ name, damaged, original string }{
	{"GRP_TXT, two 2-byte hops became eleven 1-byte hops",
		"150B422AC2841122574CB2A7CCA50942423B1DE48828FCD8144541",
		"1541194D1122574CB2A50942423B1DE48828FCD8144541"},
	{"TXT_MSG, path_len 0x41 became 0x06",
		"09069560CEDAA2D80BBC950B1F5F2B79823AED8722EB45F8CC7AED066835E578069560DB55FFBC6144DA",
		"09416AC4A2D80BBC950B1F5F2B79823AED8722EB45F8CC7AED066835E578069560DB55FFBC6144DA"},
	{"GRP_TXT, path_len 0x41 became 0x0A",
		"150A241E1C60274FAEB68119B4C15C8641C2D5001A8C4C698B9529F99783ED0B2B740A9C91332BC61DB8AB6386",
		"1541241E8119B4C15C8641C2D5001A8C4C698B9529F99783ED0B2B740A9C91332BC61DB8AB6386"},
	{"GRP_TXT, hash size bits lost",
		"15127A6A1C605DC08115A17CB9D918B0128A6B3F2432F86132EFBD52C526F3459157BE19F119973402C9D2",
		"15427A6A1C608115A17CB9D918B0128A6B3F2432F86132EFBD52C526F3459157BE19F119973402C9D2"},
}

// Each pair differs only in the last payload bytes (and in the path, which
// grows per relay).
var tailDamagedFrames = []struct{ name, damaged, original string }{
	{"TXT_MSG last byte",
		"09452295642C31EC6963CEDA1875BF159EE09068E51D8EB0100468C1D8B7584AAB635577DE6CD8E4B5A76650CE326373",
		"094331ECD27326B61875BF159EE09068E51D8EB0100468C1D8B7584AAB635577DE6CD8E4B5A76650CE326371"},
	{"TXT_MSG last byte, same path",
		"09416AC4A2D88A86216829C21B08E2ED5A6C8A67D6767830E3A85CA5173339CD2F1CB9B469E31351",
		"09416AC4A2D88A86216829C21B08E2ED5A6C8A67D6767830E3A85CA5173339CD2F1CB9B469E3135B"},
	{"TXT_MSG last two bytes",
		"0944BBA0274F506A5DC07AA717F1CB97D53A773389A92738AF2AAF2FA4C52F82241E11A3E9E815D1411BD72FCFB5",
		"0941BBA07AA717F1CB97D53A773389A92738AF2AAF2FA4C52F82241E11A3E9E815D1411BD72FC9D5"},
}

func mustDecode(t *testing.T, raw string) *DecodedPacket {
	t.Helper()
	d, err := DecodePacket(raw, nil, false)
	if err != nil {
		t.Fatalf("DecodePacket(%s): %v", raw, err)
	}
	return d
}

func TestDecodeFlagsLengthDamage(t *testing.T) {
	for _, c := range lengthDamagedFrames {
		t.Run(c.name, func(t *testing.T) {
			if d := mustDecode(t, c.damaged); d.Payload.Damaged != damagedLength {
				t.Errorf("damaged frame: payload.damaged = %q; want %q", d.Payload.Damaged, damagedLength)
			}
			if d := mustDecode(t, c.original); d.Payload.Damaged != "" {
				t.Errorf("intact original: payload.damaged = %q; want none", d.Payload.Damaged)
			}
		})
	}
	for _, c := range tailDamagedFrames {
		for _, raw := range []string{c.damaged, c.original} {
			if d := mustDecode(t, raw); d.Payload.Damaged != "" {
				t.Errorf("%s: a well-formed frame is flagged %q by length", c.name, d.Payload.Damaged)
			}
		}
	}
}

// A length-damaged frame's hops are payload bytes: they must not refresh the
// nodes whose prefix they happen to match.
func TestLengthDamagedPathIsNoEvidence(t *testing.T) {
	msg := &MQTTPacketMessage{Raw: lengthDamagedFrames[0].damaged}
	pd := BuildPacketData(msg, mustDecode(t, msg.Raw), "obs", "TUL", nil)
	if pd.Damaged != damagedLength {
		t.Fatalf("PacketData.Damaged = %q; want %q", pd.Damaged, damagedLength)
	}
	if pathHopsTransmitted(pd) {
		t.Error("pathHopsTransmitted = true for a length-damaged flood frame")
	}
	msg = &MQTTPacketMessage{Raw: lengthDamagedFrames[0].original}
	if pd = BuildPacketData(msg, mustDecode(t, msg.Raw), "obs", "TUL", nil); !pathHopsTransmitted(pd) {
		t.Error("pathHopsTransmitted = false for the intact original")
	}
	// A tail copy really travelled the path it lists.
	d := mustDecode(t, tailDamagedFrames[0].damaged)
	d.Payload.Damaged, d.Payload.DamagedOf = damagedTail, "0000000000000000"
	msg = &MQTTPacketMessage{Raw: tailDamagedFrames[0].damaged}
	if pd = BuildPacketData(msg, d, "obs", "TUL", nil); !pathHopsTransmitted(pd) {
		t.Error("pathHopsTransmitted = false for a tail-damaged copy")
	}
}

func TestMarkTailDamage(t *testing.T) {
	t0 := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	for _, c := range tailDamagedFrames {
		t.Run(c.name, func(t *testing.T) {
			x := newTwinIndex(twinWindow, twinIndexCap)
			orig, dmg := mustDecode(t, c.original), mustDecode(t, c.damaged)
			origHash, dmgHash := ComputeContentHash(c.original), ComputeContentHash(c.damaged)
			if origHash == dmgHash {
				t.Fatal("fixture: both frames have one content hash")
			}
			markTailDamage(x, orig, origHash, t0)
			if orig.Payload.Damaged != "" {
				t.Fatalf("original flagged %q", orig.Payload.Damaged)
			}
			// A second observation of the original is still the original.
			again := mustDecode(t, c.original)
			markTailDamage(x, again, origHash, t0.Add(time.Second))
			if again.Payload.Damaged != "" {
				t.Fatalf("original's second observation flagged %q", again.Payload.Damaged)
			}
			markTailDamage(x, dmg, dmgHash, t0.Add(3*time.Second))
			if dmg.Payload.Damaged != damagedTail || dmg.Payload.DamagedOf != origHash {
				t.Fatalf("copy: damaged=%q of=%q; want %q of %q", dmg.Payload.Damaged, dmg.Payload.DamagedOf, damagedTail, origHash)
			}
			// Every later observation of the copy gets the same answer.
			later := mustDecode(t, c.damaged)
			markTailDamage(x, later, dmgHash, t0.Add(9*time.Second))
			if later.Payload.DamagedOf != origHash {
				t.Errorf("copy's second observation: of=%q; want %q", later.Payload.DamagedOf, origHash)
			}
		})
	}
}

func TestMarkTailDamageLeavesOthersAlone(t *testing.T) {
	t0 := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	c := tailDamagedFrames[1]

	t.Run("outside the window", func(t *testing.T) {
		x := newTwinIndex(twinWindow, twinIndexCap)
		markTailDamage(x, mustDecode(t, c.original), ComputeContentHash(c.original), t0)
		d := mustDecode(t, c.damaged)
		markTailDamage(x, d, ComputeContentHash(c.damaged), t0.Add(twinWindow+time.Second))
		if d.Payload.Damaged != "" {
			t.Errorf("flagged %q after the window", d.Payload.Damaged)
		}
	})
	t.Run("difference before the last two bytes", func(t *testing.T) {
		x := newTwinIndex(twinWindow, twinIndexCap)
		markTailDamage(x, mustDecode(t, c.original), ComputeContentHash(c.original), t0)
		other := c.original[:len(c.original)-6] + "00" + c.original[len(c.original)-4:]
		d := mustDecode(t, other)
		markTailDamage(x, d, ComputeContentHash(other), t0.Add(time.Second))
		if d.Payload.Damaged != "" {
			t.Errorf("flagged %q for a payload that differs earlier", d.Payload.Damaged)
		}
	})
	t.Run("another payload type", func(t *testing.T) {
		x := newTwinIndex(twinWindow, twinIndexCap)
		markTailDamage(x, mustDecode(t, c.original), ComputeContentHash(c.original), t0)
		// Same bytes under a REQ header (0x01 = FLOOD REQ; 0x09 = FLOOD TXT_MSG).
		other := "01" + c.damaged[2:]
		d := mustDecode(t, other)
		markTailDamage(x, d, ComputeContentHash(other), t0.Add(time.Second))
		if d.Payload.Damaged != "" {
			t.Errorf("flagged %q across payload types", d.Payload.Damaged)
		}
	})
	t.Run("types without the block layout", func(t *testing.T) {
		x := newTwinIndex(twinWindow, twinIndexCap)
		// Two CONTROL frames (0x2D = FLOOD CONTROL) differing in the last byte.
		a, b := "2D00"+"8100112233445566778899AABBCCDDEEFF0011", "2D00"+"8100112233445566778899AABBCCDDEEFF0012"
		markTailDamage(x, mustDecode(t, a), ComputeContentHash(a), t0)
		d := mustDecode(t, b)
		markTailDamage(x, d, ComputeContentHash(b), t0.Add(time.Second))
		if d.Payload.Damaged != "" {
			t.Errorf("CONTROL flagged %q", d.Payload.Damaged)
		}
	})
	t.Run("length damage is not also a tail copy", func(t *testing.T) {
		x := newTwinIndex(twinWindow, twinIndexCap)
		l := lengthDamagedFrames[0]
		markTailDamage(x, mustDecode(t, l.original), ComputeContentHash(l.original), t0)
		d := mustDecode(t, l.damaged)
		markTailDamage(x, d, ComputeContentHash(l.damaged), t0.Add(time.Second))
		if d.Payload.Damaged != damagedLength || d.Payload.DamagedOf != "" {
			t.Errorf("damaged=%q of=%q; want %q with no original", d.Payload.Damaged, d.Payload.DamagedOf, damagedLength)
		}
		if len(x.order) != 1 {
			t.Errorf("index holds %d entries; a length-damaged frame must not be remembered", len(x.order))
		}
	})
}

// The index is bounded by entries and by age, whatever the feed does.
func TestTwinIndexIsBounded(t *testing.T) {
	t0 := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	const capacity = 64
	x := newTwinIndex(twinWindow, capacity)
	payload := func(i int) []byte {
		p := make([]byte, 20)
		p[4], p[5], p[6] = byte(i), byte(i>>8), byte(i>>16)
		return p
	}
	for i := 0; i < 10*capacity; i++ {
		x.originalOf(PayloadTXT_MSG, payload(i), fmt.Sprintf("%016x", i), t0)
		if len(x.order) > capacity || len(x.byKey) > capacity {
			t.Fatalf("after %d inserts: %d ordered, %d keyed; cap %d", i+1, len(x.order), len(x.byKey), capacity)
		}
	}
	// The newest entry is still found; the oldest was evicted.
	last := 10*capacity - 1
	twin := payload(last)
	twin[19] ^= 0x01
	if got := x.originalOf(PayloadTXT_MSG, twin, "ffffffffffffffff", t0); got != fmt.Sprintf("%016x", last) {
		t.Errorf("newest entry: original = %q", got)
	}
	x.originalOf(PayloadTXT_MSG, payload(0), "eeeeeeeeeeeeeeee", t0.Add(twinWindow+time.Second))
	if len(x.order) != 1 || len(x.byKey) != 1 {
		t.Errorf("after the window: %d ordered, %d keyed; want only the new entry", len(x.order), len(x.byKey))
	}
}

// A re-decode (channel key backfill) keeps a stored tail flag and never
// invents one.
func TestCarryTailDamage(t *testing.T) {
	for _, c := range []struct {
		name, stored, wantDamaged, wantOf string
	}{
		{"tail flag kept", `{"type":"GRP_TXT","damaged":"tail","damagedOf":"916637052777b950"}`, damagedTail, "916637052777b950"},
		{"no flag", `{"type":"GRP_TXT"}`, "", ""},
		{"length is the decoder's to set", `{"type":"GRP_TXT","damaged":"length"}`, "", ""},
		{"text that mentions the key", `{"type":"CHAN","text":"\"damaged\":\"tail\""}`, "", ""},
		{"not JSON", `"damaged"`, "", ""},
	} {
		p := Payload{Type: "CHAN"}
		carryTailDamage(c.stored, &p)
		if p.Damaged != c.wantDamaged || p.DamagedOf != c.wantOf {
			t.Errorf("%s: damaged=%q of=%q; want %q of %q", c.name, p.Damaged, p.DamagedOf, c.wantDamaged, c.wantOf)
		}
	}
}

// The damaged counters count stored packets by kind, once per packet: a
// second reception of the same packet and a clean packet add nothing.
func TestDamagedPacketsAreCounted(t *testing.T) {
	s := newTestStore(t)
	insert := func(hash, damaged string) {
		t.Helper()
		if _, err := s.InsertTransmission(&PacketData{
			RawHex: "0A00D69FD7A5A7475DB07337749AE61FA53A4788E976", Timestamp: "2026-12-21T00:00:00Z",
			ObserverID: "obs1", Hash: hash, RouteType: 1, PayloadType: 2, PathJSON: "[]",
			DecodedJSON: `{"type":"TXT_MSG"}`, Damaged: damaged,
		}); err != nil {
			t.Fatal(err)
		}
	}
	insert("dmgcount-len-1", damagedLength)
	insert("dmgcount-len-1", damagedLength) // same packet heard again
	insert("dmgcount-len-2", damagedLength)
	insert("dmgcount-tail-1", damagedTail)
	insert("dmgcount-clean", "")
	if l, tl := s.Stats.DamagedLength.Load(), s.Stats.DamagedTail.Load(); l != 2 || tl != 1 {
		t.Errorf("damaged counters: length %d, tail %d; want 2 and 1", l, tl)
	}
}

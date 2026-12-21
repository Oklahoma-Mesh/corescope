package main

import (
	"encoding/json"
	"strings"
	"sync"
	"time"
)

// Damaged-in-transit detection. Two kinds of damaged frame are relayed on
// real meshes and reach observers with a valid LoRa CRC:
//
//   - "length": the first bytes of the frame were overwritten, usually
//     including path_len, so the path/payload boundary moved. What is left as
//     payload has a length the firmware cannot produce for its type, and the
//     "hops" are payload bytes (meshcore-dev/MeshCore#4039).
//   - "tail": the last one or two payload bytes changed. The frame is
//     well-formed and its path is real, but it has a new content hash, so it
//     floods a second time beside the intact original
//     (meshcore-dev/MeshCore#4040).
//
// A damaged packet is stored like any other, with payload.damaged set, so it
// stays inspectable; consumers decide what to leave out.
const (
	damagedLength = "length"
	damagedTail   = "tail"
)

// The encrypted payload layouts, from firmware src/Mesh.cpp: each is a fixed
// prefix followed by Utils::encryptThenMAC, a 2-byte MAC (CIPHER_MAC_SIZE)
// and whole 16-byte AES blocks (CIPHER_BLOCK_SIZE).
const (
	cipherBlockSize   = 16
	datagramPrefixLen = 4  // createDatagram, createPathReturn: dest hash, src hash, MAC
	groupPrefixLen    = 3  // createGroupDatagram: channel hash, MAC
	anonPrefixLen     = 35 // createAnonDatagram: dest hash, sender public key, MAC
)

// encryptedPrefixLen is the fixed prefix of an encrypted payload type, or 0
// for a type whose length follows no such rule (ACK is 4, 5 or 6 bytes,
// ADVERT carries variable app data, TRACE grows per hop, and so on).
func encryptedPrefixLen(payloadType int) int {
	switch payloadType {
	case PayloadREQ, PayloadRESPONSE, PayloadTXT_MSG, PayloadPATH:
		return datagramPrefixLen
	case PayloadGRP_TXT, PayloadGRP_DATA:
		return groupPrefixLen
	case PayloadANON_REQ:
		return anonPrefixLen
	}
	return 0
}

// impossiblePayloadLen reports a payload length the firmware cannot produce
// for payloadType: an encrypted type that is not its prefix plus at least one
// whole cipher block, or one of the payload types the firmware does not
// define (12, 13, 14).
func impossiblePayloadLen(payloadType, n int) bool {
	if prefix := encryptedPrefixLen(payloadType); prefix > 0 {
		return n < prefix+cipherBlockSize || (n-prefix)%cipherBlockSize != 0
	}
	return payloadType > PayloadCONTROL && payloadType != PayloadRAW_CUSTOM
}

const (
	// twinWindow is how long after a packet a copy of it can still arrive.
	// Measured on a week of one mesh (55,043 packets): 634 copies within
	// 30 s, 2 more within 10 minutes.
	twinWindow = 30 * time.Second
	// twinIndexCap bounds the index however busy the feed is.
	twinIndexCap = 4096
)

type twinEntry struct {
	key  string
	hash string
	at   time.Time
}

// twinIndex remembers the recent well-formed encrypted payloads by everything
// but their last two bytes, to recognise a tail-damaged copy when it arrives.
// The key includes the MAC, so two different messages do not share one.
type twinIndex struct {
	mu     sync.Mutex
	byKey  map[string]twinEntry
	order  []twinEntry // insertion order, for eviction
	window time.Duration
	cap    int
}

func newTwinIndex(window time.Duration, capacity int) *twinIndex {
	return &twinIndex{byKey: make(map[string]twinEntry), window: window, cap: capacity}
}

// recentPayloads is the ingestor's one index: every MQTT source feeds it.
var recentPayloads = newTwinIndex(twinWindow, twinIndexCap)

// originalOf returns the content hash of the packet that hash is a
// tail-damaged copy of, or "" when it is not one. The first packet seen with
// a given payload body is taken as the original, and is remembered.
func (x *twinIndex) originalOf(payloadType int, payload []byte, hash string, now time.Time) string {
	prefix := encryptedPrefixLen(payloadType)
	if prefix == 0 || hash == "" || impossiblePayloadLen(payloadType, len(payload)) {
		return ""
	}
	key := string(rune(payloadType)) + string(payload[:len(payload)-2])

	x.mu.Lock()
	defer x.mu.Unlock()
	x.evict(now)
	if e, ok := x.byKey[key]; ok && now.Sub(e.at) <= x.window {
		if e.hash == hash {
			return ""
		}
		return e.hash
	}
	e := twinEntry{key: key, hash: hash, at: now}
	x.byKey[key] = e
	x.order = append(x.order, e)
	return ""
}

// evict drops entries older than the window, and the oldest beyond the cap.
// Caller holds x.mu.
func (x *twinIndex) evict(now time.Time) {
	n := 0
	for n < len(x.order) && (now.Sub(x.order[n].at) > x.window || len(x.order)-n >= x.cap) {
		e := x.order[n]
		if cur, ok := x.byKey[e.key]; ok && cur.hash == e.hash && cur.at.Equal(e.at) {
			delete(x.byKey, e.key)
		}
		n++
	}
	if n > 0 {
		x.order = append(x.order[:0], x.order[n:]...)
	}
}

// markTailDamage flags decoded as a tail-damaged copy when its payload body
// matches a different packet seen within the window. A length-damaged packet
// is left as it is.
func markTailDamage(x *twinIndex, decoded *DecodedPacket, hash string, now time.Time) {
	if decoded == nil || decoded.Payload.Damaged != "" {
		return
	}
	if orig := x.originalOf(decoded.Header.PayloadType, decoded.payloadRaw, hash, now); orig != "" {
		decoded.Payload.Damaged = damagedTail
		decoded.Payload.DamagedOf = orig
	}
}

// carryTailDamage copies a stored tail-damage flag onto p. A re-decode of the
// raw frame cannot rediscover it: the original is no longer in the index.
func carryTailDamage(storedJSON string, p *Payload) {
	if !strings.Contains(storedJSON, `"damaged"`) {
		return
	}
	var old struct {
		Damaged   string `json:"damaged"`
		DamagedOf string `json:"damagedOf"`
	}
	if json.Unmarshal([]byte(storedJSON), &old) == nil && old.Damaged == damagedTail && p.Damaged == "" {
		p.Damaged, p.DamagedOf = old.Damaged, old.DamagedOf
	}
}

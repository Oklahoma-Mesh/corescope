package dbschema

import (
	"math"
	"strconv"
	"strings"
)

// CanonicalRadio normalises an observer's "MHz,kHz,SF,CR" so that one setting
// reads the same from every client: "869.4320068,62.5,7,5" (a float32
// frequency printed in full) and "869.432,62.50,7,5" both become
// "869.432,62.5,7,5". Anything that does not parse as four finite numbers is
// returned trimmed, as is. Shared by the ingestor (what it stores) and the
// server (what a filter asks for).
func CanonicalRadio(s string) string {
	s = strings.TrimSpace(s)
	parts := strings.Split(s, ",")
	if len(parts) != 4 {
		return s
	}
	freq, err1 := strconv.ParseFloat(strings.TrimSpace(parts[0]), 64)
	bw, err2 := strconv.ParseFloat(strings.TrimSpace(parts[1]), 64)
	sf, err3 := strconv.Atoi(strings.TrimSpace(parts[2]))
	cr, err4 := strconv.Atoi(strings.TrimSpace(parts[3]))
	if err1 != nil || err2 != nil || err3 != nil || err4 != nil ||
		math.IsInf(freq, 0) || math.IsNaN(freq) || math.IsInf(bw, 0) || math.IsNaN(bw) {
		return s
	}
	return strconv.FormatFloat(math.Round(freq*1000)/1000, 'f', -1, 64) + "," +
		strconv.FormatFloat(math.Round(bw*100)/100, 'f', -1, 64) + "," +
		strconv.Itoa(sf) + "," + strconv.Itoa(cr)
}

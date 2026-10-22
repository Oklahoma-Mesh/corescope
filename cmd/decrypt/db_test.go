package main

import (
	"crypto/aes"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math/rand"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/meshcore-analyzer/channel"
	"github.com/meshcore-analyzer/pgconn"
)

// grpTxtHex builds a flood GRP_TXT packet on channel ch from sender with
// text at unix time ts, encrypted as the firmware does (AES-128-ECB,
// HMAC-SHA256 truncated to 2 bytes).
func grpTxtHex(ch, sender, text string, ts uint32) string {
	key := channel.DeriveKey(ch)
	plain := make([]byte, 5)
	binary.LittleEndian.PutUint32(plain, ts)
	plain = append(plain, []byte(sender+": "+text+"\x00")...)
	if pad := len(plain) % aes.BlockSize; pad != 0 {
		plain = append(plain, make([]byte, aes.BlockSize-pad)...)
	}
	block, _ := aes.NewCipher(key)
	ct := make([]byte, len(plain))
	for i := 0; i < len(plain); i += aes.BlockSize {
		block.Encrypt(ct[i:i+aes.BlockSize], plain[i:i+aes.BlockSize])
	}
	secret := make([]byte, 32)
	copy(secret, key)
	h := hmac.New(sha256.New, secret)
	h.Write(ct)
	// header: payload type 5 (GRP_TXT), route type 1 (flood); path byte: no hops
	pkt := append([]byte{5<<2 | 1, 0x00, channel.ChannelHash(key)}, h.Sum(nil)[:2]...)
	return hex.EncodeToString(append(pkt, ct...))
}

// seedDecrypt writes one #test message heard by two observers, one of them
// unknown, and one packet of another channel. idxCol is the observers key.
func seedDecrypt(t *testing.T, db *sql.DB, idxCol string) {
	t.Helper()
	stmts := []string{
		`CREATE TABLE transmissions (id INTEGER PRIMARY KEY, hash TEXT, raw_hex TEXT, first_seen TEXT, payload_type INTEGER, decoded_json TEXT)`,
		`CREATE TABLE observations (id INTEGER PRIMARY KEY, transmission_id INTEGER, observer_idx INTEGER, snr REAL, rssi REAL, timestamp INTEGER)`,
		`CREATE TABLE observers (` + idxCol + ` INTEGER PRIMARY KEY, id TEXT, name TEXT)`,
		`INSERT INTO observers (` + idxCol + `, id, name) VALUES (7, 'abc', 'Hilltop')`,
		fmt.Sprintf(`INSERT INTO transmissions VALUES (1, 'h1', '%s', '2026-10-22T00:00:00Z', 5, '{"path":{"hops":["AA","BB"]}}')`, grpTxtHex("#test", "Alice", "hello", 1760000000)),
		fmt.Sprintf(`INSERT INTO transmissions VALUES (2, 'h2', '%s', '2026-10-22T00:00:01Z', 5, NULL)`, grpTxtHex("#other", "Bob", "nope", 1760000001)),
		`INSERT INTO observations VALUES (1, 1, 7, 9.5, -80, 1760000002), (2, 1, 99, 1, -100, 1760000003)`,
	}
	for _, q := range stmts {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
}

func checkDecrypted(t *testing.T, db *sql.DB, observerKey string) {
	t.Helper()
	msgs, total, decrypted, err := decryptChannel(db, observerKey, "#test")
	if err != nil {
		t.Fatal(err)
	}
	if total != 2 || decrypted != 1 || len(msgs) != 1 {
		t.Fatalf("total %d decrypted %d messages %d, want 2, 1, 1", total, decrypted, len(msgs))
	}
	m := msgs[0]
	if m.Sender != "Alice" || m.Message != "hello" || m.Hash != "h1" || len(m.Path) != 2 {
		t.Errorf("message = %+v", m)
	}
	if len(m.Observers) != 2 || m.Observers[0].Name != "Hilltop" || m.Observers[0].SNR != 9.5 || m.Observers[1].Name != "" {
		t.Errorf("observers = %+v, want Hilltop then an unknown one", m.Observers)
	}
}

func TestDecryptChannelSQLite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.db")
	w, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	// SQLite's rowid is the observers key there: an INTEGER PRIMARY KEY aliases it.
	seedDecrypt(t, w, "rowid_alias")
	w.Close()
	db, key, err := openDB(path, "")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	checkDecrypted(t, db, key)
}

func TestDecryptChannelPostgres(t *testing.T) {
	dsn := os.Getenv("CORESCOPE_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("CORESCOPE_TEST_PG_DSN not set")
	}
	admin, err := pgconn.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	schema := fmt.Sprintf("decrypt_%d", rand.Int63())
	if _, err := admin.Exec("CREATE SCHEMA " + schema); err != nil {
		t.Fatal(err)
	}
	defer admin.Exec("DROP SCHEMA " + schema + " CASCADE")
	u, _ := url.Parse(dsn)
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	w, err := pgconn.Open(u.String())
	if err != nil {
		t.Fatal(err)
	}
	seedDecrypt(t, w, "idx")
	w.Close()

	db, key, err := openDB("", u.String())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	checkDecrypted(t, db, key)
	if _, err := db.Exec(`DELETE FROM transmissions`); err == nil {
		t.Error("the Postgres session is writable")
	}
}

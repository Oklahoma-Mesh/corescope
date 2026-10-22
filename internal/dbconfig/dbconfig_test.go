package dbconfig

import "testing"

func TestGetLoadChunkSize_Default(t *testing.T) {
	var c *DBConfig
	if got := c.GetLoadChunkSize(); got != 10000 {
		t.Fatalf("nil DBConfig: got %d, want 10000", got)
	}
	c = &DBConfig{Load: &LoadConfig{}}
	if got := c.GetLoadChunkSize(); got != 10000 {
		t.Fatalf("zero chunk size: got %d, want 10000", got)
	}
}

func TestGetLoadChunkSize_Configured(t *testing.T) {
	c := &DBConfig{Load: &LoadConfig{ChunkSize: 512}}
	if got := c.GetLoadChunkSize(); got != 512 {
		t.Fatalf("got %d, want 512", got)
	}
}

package i18n

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"os"
	"strings"
	"testing"
)

func TestEmbeddedMessagesAndGzipRoundTrip(t *testing.T) {
	entries, err := os.ReadDir("messages")
	if err != nil {
		t.Fatalf("read messages dir: %v", err)
	}
	checked := 0
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		locale := strings.TrimSuffix(entry.Name(), ".json")
		raw, ok := Messages(locale)
		if !ok || !json.Valid(raw) {
			t.Fatalf("Messages(%q) invalid or missing", locale)
		}
		gz, ok := MessagesGzip(locale)
		if !ok {
			t.Fatalf("MessagesGzip(%q) missing", locale)
		}
		zr, err := gzip.NewReader(bytes.NewReader(gz))
		if err != nil {
			t.Fatalf("open gzip %q: %v", locale, err)
		}
		got, err := io.ReadAll(zr)
		closeErr := zr.Close()
		if err != nil || closeErr != nil {
			t.Fatalf("decompress %q: err=%v closeErr=%v", locale, err, closeErr)
		}
		if !bytes.Equal(raw, got) {
			t.Fatalf("MessagesGzip(%q) mismatch with Messages(%q)", locale, locale)
		}
		checked++
	}
	if checked == 0 {
		t.Fatal("expected at least one i18n message json file")
	}
}

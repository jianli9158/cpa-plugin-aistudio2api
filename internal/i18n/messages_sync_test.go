package i18n

import (
	"bytes"
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEmbeddedMessageArchivesMatchJSONSources(t *testing.T) {
	entries, err := os.ReadDir("messages")
	if err != nil {
		t.Fatalf("read messages dir: %v", err)
	}
	checked := 0
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		jsonPath := filepath.Join("messages", entry.Name())
		gzPath := jsonPath + ".gz"
		src, err := os.ReadFile(jsonPath)
		if err != nil {
			t.Fatalf("read %s: %v", jsonPath, err)
		}
		rawGZ, err := os.ReadFile(gzPath)
		if err != nil {
			t.Fatalf("read %s: %v", gzPath, err)
		}
		zr, err := gzip.NewReader(bytes.NewReader(rawGZ))
		if err != nil {
			t.Fatalf("open gzip %s: %v", gzPath, err)
		}
		got, err := io.ReadAll(zr)
		closeErr := zr.Close()
		if err != nil || closeErr != nil {
			t.Fatalf("decompress %s: err=%v closeErr=%v", gzPath, err, closeErr)
		}
		normalizedSrc := bytes.ReplaceAll(src, []byte("\r\n"), []byte("\n"))
		if !bytes.Equal(normalizedSrc, got) {
			t.Fatalf("%s out of sync with %s (src=%d bytes, gz=%d bytes)", gzPath, jsonPath, len(normalizedSrc), len(got))
		}
		checked++
	}
	if checked == 0 {
		t.Fatal("expected at least one i18n message json file")
	}
}

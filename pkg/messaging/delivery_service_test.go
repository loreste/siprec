package messaging

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"strings"
	"testing"
)

func TestContentCompressionLimits(t *testing.T) {
	d := &GuaranteedDeliveryService{}

	for _, size := range []int{10, 4096, maxDecompressedSize, maxDecompressedSize + 1} {
		want := strings.Repeat("a", size)
		stored, err := d.compressContent(want)
		if err != nil {
			t.Fatalf("size %d: compress: %v", size, err)
		}
		got, err := d.decompressContent(stored)
		if err != nil {
			t.Fatalf("size %d: decompress: %v", size, err)
		}
		if got != want {
			t.Fatalf("size %d: round trip mismatch", size)
		}
	}

	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	if _, err := gz.Write(make([]byte, maxDecompressedSize+1)); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := d.decompressContent(base64.StdEncoding.EncodeToString(buf.Bytes())); err == nil {
		t.Fatal("expected oversized decompressed content to be rejected")
	}
}

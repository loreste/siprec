package messaging

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"strings"
	"testing"

	"github.com/sirupsen/logrus"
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

func TestSendMessageMarksOnlyCompressedContent(t *testing.T) {
	d := &GuaranteedDeliveryService{
		logger:       logrus.New(),
		config:       DeliveryConfig{CompressionEnabled: true},
		pendingQueue: make(chan *PendingMessage, 1),
		metrics:      &DeliveryMetrics{},
		ctx:          context.Background(),
	}

	for size, compressed := range map[int]bool{10: false, 4096: true, maxDecompressedSize + 1: false} {
		if err := d.SendMessage("call", strings.Repeat("a", size), nil, PriorityNormal); err != nil {
			t.Fatal(err)
		}
		if msg := <-d.pendingQueue; (msg.CompressedSize > 0) != compressed {
			t.Errorf("size %d: CompressedSize = %d, want compressed = %v", size, msg.CompressedSize, compressed)
		}
	}
}

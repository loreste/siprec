package backup

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sirupsen/logrus"
)

// fakeAWS points the AWS SDK at a local server running handler.
func fakeAWS(t *testing.T, handler http.HandlerFunc) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	t.Setenv("AWS_ENDPOINT_URL", srv.URL)
}

func TestS3StorageRoundTrip(t *testing.T) {
	const content = "backup data"
	var deleted bool
	fakeAWS(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("list-type") == "2" {
			if r.URL.Query().Get("continuation-token") == "" {
				_, _ = io.WriteString(w, `<ListBucketResult><IsTruncated>true</IsTruncated><NextContinuationToken>next</NextContinuationToken><Contents><Key>pre/one</Key><Size>11</Size><LastModified>2026-01-02T03:04:05Z</LastModified></Contents></ListBucketResult>`)
			} else {
				_, _ = io.WriteString(w, `<ListBucketResult><IsTruncated>false</IsTruncated><Contents><Key>pre/two</Key><Size>22</Size><LastModified>2026-01-02T03:04:05Z</LastModified></Contents></ListBucketResult>`)
			}
			return
		}
		switch r.Method {
		case http.MethodPut:
			if r.URL.Path != "/bucket/pre/file.gz" || r.Header.Get("X-Amz-Meta-Backup_id") != "id-1" {
				t.Errorf("unexpected upload: %s %v", r.URL.Path, r.Header)
			}
		case http.MethodHead:
			w.Header().Set("X-Amz-Meta-Backup_id", "id-1")
		case http.MethodGet:
			_, _ = io.WriteString(w, content)
		case http.MethodDelete:
			deleted = true
			w.WriteHeader(http.StatusNoContent)
		}
	})

	s, err := NewS3Storage(S3Config{Bucket: "bucket", Region: "us-east-1", AccessKey: "a", SecretKey: "s", Prefix: "pre"}, logrus.New())
	if err != nil {
		t.Fatal(err)
	}

	local := filepath.Join(t.TempDir(), "file.gz")
	if err := os.WriteFile(local, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	locations, err := s.Upload(local, "id-1")
	if err != nil || len(locations) != 1 || locations[0] != "s3://bucket/pre/file.gz" {
		t.Fatalf("upload: %v %v", locations, err)
	}

	backups, err := s.List()
	if err != nil || len(backups) != 2 || backups[0].ID != "id-1" || backups[1].Size != 22 {
		t.Fatalf("list: %+v %v", backups, err)
	}

	restored := local + ".restored"
	if err := s.Download(locations[0], restored); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(restored); err != nil || string(got) != content {
		t.Fatalf("download: %q %v", got, err)
	}
	if err := s.Delete(locations[0]); err != nil || !deleted {
		t.Fatalf("delete: deleted=%v err=%v", deleted, err)
	}
}

func TestRoute53UpsertAndList(t *testing.T) {
	var change string
	fakeAWS(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost:
			body, _ := io.ReadAll(r.Body)
			change = string(body)
			_, _ = io.WriteString(w, `<ChangeResourceRecordSetsResponse><ChangeInfo><Id>/change/C1</Id><Status>PENDING</Status></ChangeInfo></ChangeResourceRecordSetsResponse>`)
		case strings.Contains(r.URL.Path, "/change/"):
			_, _ = io.WriteString(w, `<GetChangeResponse><ChangeInfo><Id>/change/C1</Id><Status>INSYNC</Status></ChangeInfo></GetChangeResponse>`)
		default:
			_, _ = io.WriteString(w, `<ListResourceRecordSetsResponse><ResourceRecordSets><ResourceRecordSet><Name>sip.example.com.</Name><Type>A</Type><TTL>60</TTL><ResourceRecords><ResourceRecord><Value>192.0.2.1</Value></ResourceRecord></ResourceRecords></ResourceRecordSet><ResourceRecordSet><Name>www.example.com.</Name><Type>A</Type></ResourceRecordSet></ResourceRecordSets></ListResourceRecordSetsResponse>`)
		}
	})

	m := NewRealRoute53Manager(AWSConfig{AccessKeyID: "a", SecretAccessKey: "s"}, "Z1", logrus.New())
	m.WaitForSync = true
	if err := m.upsertRecord(context.Background(), DNSRecord{Name: "sip.example.com", Type: "A", Value: "192.0.2.1", TTL: 60}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"<Action>UPSERT</Action>", "<Name>sip.example.com.</Name>", "<Value>192.0.2.1</Value>", "<TTL>60</TTL>"} {
		if !strings.Contains(change, want) {
			t.Errorf("change request missing %s: %s", want, change)
		}
	}

	records, err := m.listRecords(context.Background(), "sip.example.com", "A")
	if err != nil || len(records) != 1 || records[0].Value != "192.0.2.1" || records[0].TTL != 60 {
		t.Fatalf("list: %+v %v", records, err)
	}
}

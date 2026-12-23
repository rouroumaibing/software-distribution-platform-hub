package storage

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestS3PutReturnsWhenServerFailsMidStream pins #93: when PutObject returns
// early (here: the part upload is rejected with 403 before the whole body is
// consumed) Put must still return instead of waiting on the pump goroutine,
// which is blocked in pw.Write until the pipe's read end is closed.
//
// Two early-return shapes are covered, because the release path differs:
//   - transport rejection: the server refuses the part upload (403) while the
//     pump is still copying (body > one 16MiB part, which minio buffers fully
//     before sending, so smaller bodies never reach this interleaving);
//   - client-side validation: PutObject fails before any request is sent
//     (invalid bucket name) — with the original ordering this hung forever
//     on a 1KiB body.
func TestS3PutReturnsWhenServerFailsMidStream(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch {
		case r.Method == http.MethodPost && q.Has("uploads"):
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(`<?xml version="1.0"?><InitiateMultipartUploadResult><Bucket>bucket</Bucket><Key>k</Key><UploadId>up-1</UploadId></InitiateMultipartUploadResult>`))
		case r.Method == http.MethodPut && q.Get("uploadId") != "":
			// Reject without reading the body: PutObject returns now, while
			// the pump is still copying the remainder of src into the pipe.
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`<Error><Code>AccessDenied</Code></Error>`))
		default:
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	defer srv.Close()

	s, err := NewS3(S3Config{
		Endpoint:  strings.TrimPrefix(srv.URL, "http://"),
		AccessKey: "ak", SecretKey: "sk", Bucket: "bucket", Region: "us-east-1",
	})
	if err != nil {
		t.Fatalf("NewS3: %v", err)
	}

	// 32MiB: part 1 (16MiB) is sent and rejected; the pump is still pushing
	// part 2 into the pipe when PutObject returns.
	body := strings.NewReader(strings.Repeat("x", 32<<20))

	done := make(chan error, 1)
	go func() {
		_, err := s.Put(context.Background(), "components/abc/app.tar.gz", body, 0)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("Put must surface the mid-stream failure, got nil")
		}
	case <-time.After(15 * time.Second):
		t.Fatal("Put did not return: caller and pump goroutine are deadlocked on the pipe (#93)")
	}
}

// TestS3PutReturnsWhenClientRejectsBeforeRequest: PutObject returns without
// touching the network. The pump is mid-copy for a body larger than the pipe
// buffer, so waiting on pumpErr before closing pr would never return.
func TestS3PutReturnsWhenClientRejectsBeforeRequest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()
	// "x" fails minio's bucket-name validation inside PutObject.
	s, err := NewS3(S3Config{
		Endpoint:  strings.TrimPrefix(srv.URL, "http://"),
		AccessKey: "ak", SecretKey: "sk", Bucket: "x", Region: "us-east-1",
	})
	if err != nil {
		t.Fatalf("NewS3: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := s.Put(context.Background(), "components/abc/app.tar.gz", strings.NewReader(strings.Repeat("x", 1<<20)), 0)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("Put must surface the client-side rejection, got nil")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Put did not return after a client-side PutObject rejection (#93)")
	}
}

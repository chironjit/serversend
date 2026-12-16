package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chironjit/serversend/apps/server/internal/httpapi"
	"github.com/chironjit/serversend/shared/api"
	"github.com/chironjit/serversend/shared/client"
	"github.com/chironjit/serversend/shared/protocol"
	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
)

func transferHandler(s *Server) http.Handler {
	return httpapi.New(s.ready, httpapi.WithIdentity(s.signIdentity), httpapi.WithAuthentication(s.accounts), httpapi.WithTransfers(s.transfers), httpapi.WithHTTP3(), httpapi.WithRequestTimeout(s.requestTimeout))
}

// A multi-chunk file travels as overlapping chunk requests and is stored
// intact. A restarted server with a short request deadline then accepts file
// bodies that outlive the deadline while they progress, cuts off stalled ones,
// and keeps the deadline strict for control requests.
func TestConcurrentChunksAndProgressDeadlines(t *testing.T) {
	cfg := fixture(t)
	var authorization string // the client does not expose its access token
	var stored api.FinalizeResult
	var expected []byte
	t.Run("concurrent chunks", func(t *testing.T) {
		s, err := New(t.Context(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		var mu sync.Mutex
		inFlight, most := 0, 0
		api := transferHandler(s)
		origin := startDualServer(t, s, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/chunks/") {
				mu.Lock()
				inFlight++
				most = max(most, inFlight)
				authorization = r.Header.Get("Authorization")
				mu.Unlock()
				defer func() { mu.Lock(); inFlight--; mu.Unlock() }()
			}
			api.ServeHTTP(w, r)
		}))
		probe, err := client.Probe(t.Context(), origin)
		if err != nil {
			t.Fatal(err)
		}
		issued, err := s.accounts.BootstrapAdmin(t.Context(), "uploader")
		if err != nil {
			t.Fatal(err)
		}
		if _, err = s.db.Exec(`UPDATE accounts SET role='user' WHERE username='uploader'`); err != nil {
			t.Fatal(err)
		}
		c, _ := onboardedTransportClient(t, origin, probe.Fingerprint, "uploader", issued.TemporaryPassword, client.TransportOptions{PreferHTTP3: true})
		var source string
		source, expected = writeFixture(t, t.TempDir(), "large.bin", 6*(4<<20)+17)
		var last int64
		stored, err = c.Upload(t.Context(), source, func(done, total int64) {
			if done < last {
				t.Errorf("progress went from %d to %d", last, done)
			}
			last = done
		})
		if err != nil {
			t.Fatal(err)
		}
		if most < 2 || most > 3 || last != int64(len(expected)) {
			t.Fatalf("most chunks in flight: %d, final progress %d", most, last)
		}
		page, err := c.Catalog(t.Context())
		if err != nil || len(page.Entries) != 1 {
			t.Fatalf("catalog: %+v %v", page, err)
		}
		destination := filepath.Join(t.TempDir(), "restored.bin")
		if err = c.Download(t.Context(), page.Entries[0], destination, nil); err != nil {
			t.Fatal(err)
		}
		if restored, err := os.ReadFile(destination); err != nil || !bytes.Equal(restored, expected) {
			t.Fatalf("restored file differs: %v", err)
		}
	})
	if t.Failed() {
		return
	}

	const timeout = 500 * time.Millisecond
	s, err := New(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	s.requestTimeout = timeout
	origin := startDualServer(t, s, transferHandler(s))
	tcp := testClient(t, cfg)
	// The transport abandons, without closing, a connection whose request was
	// cut off; close them all so the server can drain.
	var connections []*quic.Conn
	quicTransport := &http3.Transport{TLSClientConfig: tcp.Transport.(*http.Transport).TLSClientConfig.Clone(), Dial: func(ctx context.Context, address string, tlsConfig *tls.Config, config *quic.Config) (*quic.Conn, error) {
		conn, err := quic.DialAddr(ctx, address, tlsConfig, config)
		if err == nil {
			connections = append(connections, conn)
		}
		return conn, err
	}}
	t.Cleanup(func() {
		_ = quicTransport.Close()
		for _, conn := range connections {
			_ = conn.CloseWithError(0, "")
		}
	})
	for name, hc := range map[string]*http.Client{"HTTP2": tcp, "HTTP3": {Transport: quicTransport, Timeout: 5 * time.Second}} {
		t.Run(name, func(t *testing.T) {
			// send writes the first sent of count equal pieces of body, a quarter
			// of the deadline apart, then stalls. It reports a 2xx response body.
			send := func(method, path string, header map[string]string, body []byte, sent, count int) ([]byte, bool) {
				t.Helper()
				reader, writer := io.Pipe()
				t.Cleanup(func() { writer.Close() })
				go func() {
					for i := 0; i < sent; i++ {
						if i > 0 {
							time.Sleep(timeout / 4)
						}
						if _, err := writer.Write(body[i*len(body)/count : (i+1)*len(body)/count]); err != nil {
							return
						}
					}
					if sent == count {
						writer.Close()
					}
				}()
				r, err := http.NewRequestWithContext(t.Context(), method, origin+api.BasePath+path, reader)
				if err != nil {
					t.Fatal(err)
				}
				r.ContentLength = int64(len(body))
				r.Header.Set("Authorization", authorization)
				for key, value := range header {
					r.Header.Set(key, value)
				}
				response, err := hc.Do(r)
				if err != nil {
					return nil, false
				}
				defer response.Body.Close()
				data, err := io.ReadAll(response.Body)
				return data, err == nil && response.StatusCode/100 == 2
			}
			id := func() protocol.ID {
				value := make([]byte, 16)
				_, _ = rand.Read(value)
				return protocol.ID(hex.EncodeToString(value))
			}
			data := make([]byte, 96<<10)
			_, _ = rand.Read(data)
			sum := sha256.Sum256(data)
			chunk := map[string]string{api.ChunkDigestHeader: hex.EncodeToString(sum[:]), "Content-Type": "application/octet-stream"}
			admit := func(sent, count int) (protocol.ID, bool) {
				t.Helper()
				body, _ := json.Marshal(api.CreateUploadRequest{FileID: id(), VersionID: id(), Mode: protocol.Standard, ExpectedHead: "0", ChunkCount: 1, TransmittedBytes: int64(len(data)), ManifestBytes: 512})
				response, ok := send("POST", "/uploads", map[string]string{api.IdempotencyKeyHeader: string(id()), "Content-Type": "application/json"}, body, sent, count)
				var upload api.Upload
				if ok && json.Unmarshal(response, &upload) != nil {
					t.Fatalf("admission response: %s", response)
				}
				return upload.ID, ok
			}

			start := time.Now()
			if _, ok := admit(12, 12); ok || time.Since(start) > 4*timeout {
				t.Fatalf("slow control request outlived the strict deadline (%v)", time.Since(start))
			}
			upload, ok := admit(1, 1)
			if !ok {
				t.Fatal("admission failed")
			}
			start = time.Now()
			if _, ok = send("PUT", "/uploads/"+string(upload)+"/chunks/0", chunk, data, 12, 12); !ok || time.Since(start) < 2*timeout {
				t.Fatalf("slow progressing chunk: accepted=%v after %v", ok, time.Since(start))
			}
			if upload, ok = admit(1, 1); !ok {
				t.Fatal("second admission failed")
			}
			start = time.Now()
			if _, ok = send("PUT", "/uploads/"+string(upload)+"/chunks/0", chunk, data, 3, 12); ok || time.Since(start) > 4*timeout {
				t.Fatalf("stalled chunk: accepted=%v after %v", ok, time.Since(start))
			}

			// A slow reader keeps the server writing well past the deadline.
			r, err := http.NewRequestWithContext(t.Context(), "GET", origin+api.BasePath+"/files/"+string(stored.FileID)+"/versions/"+string(stored.VersionID)+"/chunks/0", nil)
			if err != nil {
				t.Fatal(err)
			}
			r.Header.Set("Authorization", authorization)
			start = time.Now()
			response, err := hc.Do(r)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			received, piece := make([]byte, 0, 4<<20), make([]byte, 128<<10)
			for err == nil {
				var n int
				n, err = io.ReadFull(response.Body, piece)
				received = append(received, piece[:n]...)
				time.Sleep(timeout / 12)
			}
			if !bytes.Equal(received, expected[:4<<20]) || time.Since(start) < 2*timeout {
				t.Fatalf("slow download: %d bytes after %v: %v", len(received), time.Since(start), err)
			}
		})
	}
}

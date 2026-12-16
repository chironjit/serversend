package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/chironjit/serversend/shared/protocol"
)

const capabilitiesJSON = `{"protocol_versions":[1],"transports":["h2","h3"],"limits":{"min_chunk_bytes":4,"max_chunk_bytes":8,"max_request_bytes":16,"max_manifest_bytes":16,"max_chunks":2}}`

func TestCapabilitiesRoundTrip(t *testing.T) {
	got, err := DecodeCapabilities(strings.NewReader(capabilitiesJSON))
	if err != nil {
		t.Fatal(err)
	}
	want := Capabilities{ProtocolVersions: []protocol.Version{1}, Transports: []Transport{HTTP2, HTTP3}, Limits: protocol.TransferLimits{MinChunkBytes: 4, MaxChunkBytes: 8, MaxRequestBytes: 16, MaxManifestBytes: 16, MaxChunks: 2}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
	encoded, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if string(encoded) != capabilitiesJSON {
		t.Fatalf("wire contract changed: %s", encoded)
	}
	for _, transport := range []Transport{HTTP2, HTTP3} {
		if !got.SupportsTransport(transport) {
			t.Fatalf("missing transport %q", transport)
		}
	}
	if got.SupportsTransport("http1") {
		t.Fatal("unadvertised transport accepted")
	}
}

func TestDecodeCapabilitiesInvalid(t *testing.T) {
	tests := map[string]string{
		"empty": "", "null": "null", "missing fields": `{}`, "array": `[]`,
		"broken JSON": `{`, "trailing document": capabilitiesJSON + `{}`,
		"no versions":         strings.Replace(capabilitiesJSON, `[1]`, `[]`, 1),
		"zero version":        strings.Replace(capabilitiesJSON, `[1]`, `[0]`, 1),
		"negative version":    strings.Replace(capabilitiesJSON, `[1]`, `[-1]`, 1),
		"overflow version":    strings.Replace(capabilitiesJSON, `[1]`, `[65536]`, 1),
		"fractional version":  strings.Replace(capabilitiesJSON, `[1]`, `[1.5]`, 1),
		"duplicate versions":  strings.Replace(capabilitiesJSON, `[1]`, `[1,1]`, 1),
		"no transports":       strings.Replace(capabilitiesJSON, `["h2","h3"]`, `[]`, 1),
		"empty transport":     strings.Replace(capabilitiesJSON, `"h2"`, `""`, 1),
		"duplicate transport": strings.Replace(capabilitiesJSON, `"h3"`, `"h2"`, 1),
		"invalid limits":      strings.Replace(capabilitiesJSON, `"max_chunks":2`, `"max_chunks":0`, 1),
		"overflow size":       strings.Replace(capabilitiesJSON, `"max_chunks":2`, `"max_chunks":9223372036854775808`, 1),
	}
	for name, body := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := DecodeCapabilities(strings.NewReader(body))
			if err == nil || !reflect.DeepEqual(got, Capabilities{}) {
				t.Fatalf("got (%#v, %v), want zero value and error", got, err)
			}
		})
	}
}

func TestDecodeCapabilitiesAdditiveCompatibility(t *testing.T) {
	body := strings.Replace(capabilitiesJSON, `[1]`, `[1,2]`, 1)
	body = strings.Replace(body, `"h3"`, `"future"`, 1)
	body = strings.Replace(body, `"limits":`, `"future_field":{"enabled":true},"limits":`, 1)
	got, err := DecodeCapabilities(strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if got.SupportsTransport(HTTP3) || !got.SupportsTransport(HTTP2) {
		t.Fatal("unknown transport confused with a supported transport")
	}
	if selected, err := protocol.NegotiateVersion([]protocol.Version{1}, got.ProtocolVersions); selected != 1 || err != nil {
		t.Fatalf("selection = %v, %v", selected, err)
	}
}

func TestDecodeCapabilitiesSizeBound(t *testing.T) {
	body := capabilitiesJSON + strings.Repeat(" ", MaxCapabilitiesBytes-len(capabilitiesJSON))
	if _, err := DecodeCapabilities(strings.NewReader(body)); err != nil {
		t.Fatalf("exact bound rejected: %v", err)
	}
	reader := bytes.NewReader([]byte(body + "  more unread data"))
	if _, err := DecodeCapabilities(reader); !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("got %v, want ErrResponseTooLarge", err)
	}
	if reader.Len() == 0 {
		t.Fatal("read the entire oversized response")
	}
}

type failedReader struct{}

func (failedReader) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

func TestDecodeCapabilitiesReadFailure(t *testing.T) {
	if _, err := DecodeCapabilities(failedReader{}); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("got %v, want read failure", err)
	}
}

func TestBatchLimitsAreNegotiated(t *testing.T) {
	legacy, err := DecodeCapabilities(strings.NewReader(capabilitiesJSON))
	if err != nil {
		t.Fatal(err)
	}
	if got := legacy.BatchLimits(); got != (BatchLimits{MaxFiles: 256, MaxBytes: 16, MaxHeaderBytes: MaxControlBytes}) {
		t.Fatalf("legacy limits: %+v", got)
	}
	advertise := func(batch string) (Capabilities, error) {
		return DecodeCapabilities(strings.NewReader(strings.TrimSuffix(capabilitiesJSON, "}") + `,"features":["batch_upload","batch_upload_target"],"batch":` + batch + `}`))
	}
	current, err := advertise(`{"max_files":1000,"max_bytes":1000000,"max_header_bytes":500000}`)
	if err != nil || !current.Supports(FeatureBatchTarget) || current.BatchLimits() != (BatchLimits{MaxFiles: 1000, MaxBytes: 1000000, MaxHeaderBytes: 500000}) {
		t.Fatalf("advertised limits: %+v, %v", current.BatchLimits(), err)
	}
	// A later server may allow more than this version can send or decode.
	future, err := advertise(`{"max_files":1000000,"max_bytes":1099511627776,"max_header_bytes":1073741824}`)
	if err != nil || future.BatchLimits() != (BatchLimits{MaxFiles: MaxBatchFiles, MaxBytes: MaxBatchBytes, MaxHeaderBytes: MaxBatchHeaderBytes}) {
		t.Fatalf("clamped limits: %+v, %v", future.BatchLimits(), err)
	}
	if _, err := advertise(`{"max_files":0,"max_bytes":1,"max_header_bytes":1}`); err == nil {
		t.Fatal("accepted empty batch limits")
	}

	limits := protocol.TransferLimits{MinChunkBytes: 4, MaxChunkBytes: 8, MaxRequestBytes: 16, MaxManifestBytes: 16, MaxChunks: 2}
	file := func(key byte, head protocol.Revision, resolve bool) BatchUploadFile {
		id := func(c byte) protocol.ID { return protocol.ID(strings.Repeat(string([]byte{key, c}), 16)) }
		return BatchUploadFile{IdempotencyKey: string(id('0')), Manifest: []byte("{}"), ResolveTarget: resolve,
			CreateUploadRequest: CreateUploadRequest{FileID: id('1'), VersionID: id('2'), Mode: protocol.Standard, ExpectedHead: head, ManifestBytes: 2}}
	}
	two := BatchLimits{MaxFiles: 2, MaxBytes: 64, MaxHeaderBytes: 64}
	if err := (BatchUploadRequest{Files: []BatchUploadFile{file('a', "0", true), file('b', "7", false)}}).Validate(limits, two); err != nil {
		t.Fatal(err)
	}
	if (BatchUploadRequest{Files: []BatchUploadFile{file('a', "0", true), file('b', "0", true), file('c', "0", true)}}).Validate(limits, two) == nil {
		t.Fatal("accepted more files than advertised")
	}
	// The server chooses the head with the target; a client cannot also name one.
	if (BatchUploadRequest{Files: []BatchUploadFile{file('a', "7", true)}}).Validate(limits, two) == nil {
		t.Fatal("accepted a resolved target with an expected head")
	}
	// A full batch of small files must fit at 50 ms a file.
	if BatchTimeout(1<<20) < MaxBatchFiles*50*time.Millisecond || BatchTimeout(MaxBatchBytes) != BatchTimeout(0)+4*time.Minute {
		t.Fatalf("timeouts: %v %v", BatchTimeout(1<<20), BatchTimeout(MaxBatchBytes))
	}
}

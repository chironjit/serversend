package client

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/chironjit/serversend/shared/api"
	"github.com/chironjit/serversend/shared/protocol"
)

// Trust contains public material only. An empty AuthorityPEM uses OS roots.
// Private anchors must be supplied by the operator through a trusted channel.
type Trust struct {
	AuthorityPEM string                   `json:"authority_pem,omitempty"`
	Identity     protocol.TrustedIdentity `json:"identity"`
}

type identityVerifier struct {
	mu    sync.Mutex
	trust Trust
	log   *logSink
}

func AuthorityFingerprint(authority string) (string, error) {
	if len(authority) > 64<<10 {
		return "", errors.New("certificate exceeds limit")
	}
	block, rest := pem.Decode([]byte(authority))
	if block == nil || block.Type != "CERTIFICATE" || len(block.Headers) != 0 || !bytes.HasPrefix(bytes.TrimSpace([]byte(authority)), []byte("-----BEGIN CERTIFICATE-----")) || len(bytes.TrimSpace(rest)) != 0 {
		return "", errors.New("choose one public CA certificate in PEM format")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil || !cert.IsCA || !cert.BasicConstraintsValid || cert.KeyUsage&x509.KeyUsageCertSign == 0 {
		return "", errors.New("choose the server's public CA certificate")
	}
	return fingerprint(cert), nil
}

// NewVerified gates every newly established multiplexed connection with a
// TLS-channel-bound identity proof before sending any application credential.
// A zero identity is paired using verified TLS and must be saved before login.
func NewVerified(origin string, trust Trust) (*Client, error) {
	if err := protocol.ValidateOrigin(origin); err != nil {
		return nil, err
	}
	var roots *x509.CertPool
	if trust.AuthorityPEM != "" {
		if _, err := AuthorityFingerprint(trust.AuthorityPEM); err != nil {
			return nil, err
		}
		roots = x509.NewCertPool()
		if !roots.AppendCertsFromPEM([]byte(trust.AuthorityPEM)) {
			return nil, errors.New("invalid private CA")
		}
	}
	if trust.Identity.ServerID != "" || trust.Identity.PublicKey != "" {
		if err := trust.Identity.Validate(); err != nil {
			return nil, err
		}
	}
	sink := &logSink{}
	verifier := &identityVerifier{trust: trust, log: sink}
	h2 := &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: roots}, ForceAttemptHTTP2: true, ResponseHeaderTimeout: 60 * time.Second, TLSHandshakeTimeout: 10 * time.Second, IdleConnTimeout: 60 * time.Second}
	transport := newAdaptiveTransport(origin, h2)
	transport.authenticate = verifier.verify
	transport.log = sink
	return &Client{origin: origin, identity: verifier, log: sink, http: &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}
func (c *Client) VerifiedTrust() (Trust, error) {
	if c.identity == nil {
		return Trust{}, errors.New("repair server trust before saving credentials")
	}
	c.identity.mu.Lock()
	defer c.identity.mu.Unlock()
	if c.identity.trust.Identity.Validate() != nil {
		return Trust{}, errors.New("verify the server identity first")
	}
	return c.identity.trust, nil
}
func (c *Client) VerifyIdentity(ctx context.Context) error {
	return c.exchange(ctx, call{method: "GET", path: "/capabilities"}, nil, nil)
}
func (v *identityVerifier) verify(ctx context.Context, origin string, conn http.RoundTripper, state tls.ConnectionState) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if state.Version != tls.VersionTLS13 || len(state.VerifiedChains) == 0 || len(state.PeerCertificates) == 0 {
		v.log.log("error", "server identity rejected: connection is not verified TLS 1.3", "origin", origin)
		return ErrIdentityChanged
	}
	nonce := make([]byte, 32)
	if _, err := rand.Read(nonce); err != nil {
		return err
	}
	challenge := protocol.IdentityChallenge{Nonce: base64.RawURLEncoding.EncodeToString(nonce), Origin: origin}
	body, _ := json.Marshal(challenge)
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	request, _ := http.NewRequestWithContext(ctx, "POST", origin+api.BasePath+"/identity/proof", bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	response, err := conn.RoundTrip(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != 200 {
		// A busy or draining server is retried, not reported as a trust problem.
		if failure, e := api.DecodeError(io.LimitReader(response.Body, api.MaxEventBytes)); e == nil && failure.Retryable() {
			return failure
		}
		v.log.log("error", "server refused the identity proof request", "origin", origin, "status", response.StatusCode)
		return errors.New("server identity verification failed; repair the connection before signing in")
	}
	// A proof cut short by a timeout or a dropped connection says nothing about
	// who the server is: report it as the transport failure it is.
	raw, err := io.ReadAll(io.LimitReader(response.Body, api.MaxEventBytes+1))
	if err != nil {
		return fmt.Errorf("reading server identity proof: %w", err)
	}
	proof, err := api.DecodeIdentityProof(bytes.NewReader(raw))
	if err != nil {
		v.log.log("error", "server identity rejected: unreadable identity proof", "origin", origin, "error", err)
		return ErrIdentityChanged
	}
	trusted := v.trust.Identity
	if trusted.ServerID == "" {
		trusted = proof.TrustedIdentity
	}
	exporter, err := state.ExportKeyingMaterial(protocol.IdentityExporterLabel, nil, 32)
	if err != nil {
		return err
	}
	now := time.Now()
	if err = proof.Verify(challenge, trusted, state.PeerCertificates[0].Raw, exporter, now); err != nil {
		// Otherwise valid, but outside its time window: the clocks disagree.
		if proof.Verify(challenge, trusted, state.PeerCertificates[0].Raw, exporter, time.Unix(proof.IssuedAt, 0)) == nil {
			v.log.log("error", "server identity proof is outside its time window", "origin", origin, "error", err)
			return fmt.Errorf("this computer's clock and the server's differ by about %s; correct them and try again", now.Sub(time.Unix(proof.IssuedAt, 0)).Abs().Round(time.Second))
		}
		v.log.log("error", "server identity rejected: proof does not match the approved trust", "origin", origin, "server_id", string(proof.ServerID), "error", err)
		return ErrIdentityChanged
	}
	v.trust.Identity = trusted
	return nil
}

func (c *Client) SetInstallationID(id protocol.ID) { c.installationID = id }

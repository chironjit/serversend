// Package server composes the server process without hiding startup failures.
package server

import (
	"context"
	"crypto/tls"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/chironjit/serversend/apps/server/internal/applog"
	"github.com/chironjit/serversend/apps/server/internal/auth"
	"github.com/chironjit/serversend/apps/server/internal/auth/twofactor"
	"github.com/chironjit/serversend/apps/server/internal/config"
	"github.com/chironjit/serversend/apps/server/internal/database"
	"github.com/chironjit/serversend/apps/server/internal/httpapi"
	"github.com/chironjit/serversend/apps/server/internal/identity"
	"github.com/chironjit/serversend/apps/server/internal/instancelock"
	"github.com/chironjit/serversend/apps/server/internal/storage"
	"github.com/chironjit/serversend/apps/server/internal/uploads"
	"github.com/chironjit/serversend/shared/protocol"
)

const shutdownTimeout = 10 * time.Second

// requestTimeout bounds a whole request, except file bodies: for those it
// bounds the time without progress (see httpapi.WithRequestTimeout).
const requestTimeout = 30 * time.Second

type Server struct {
	maintenanceCancel context.CancelFunc
	maintenanceDone   chan struct{}
	logs              *applog.Store
	db                *sql.DB
	read              *sql.DB // read-only pool beside db
	store             *storage.Store
	locks             *instancelock.Locks
	tls               *tls.Config
	ca                []byte
	identity          identity.Identity
	accounts          *auth.Service
	transfers         *uploads.Service
	draining          atomic.Bool
	drainTimeout      time.Duration
	requestTimeout    time.Duration
}

// New validates TLS and writable deployment paths before creating metadata. It
// does not open a listener. Close must be called after serving has stopped.
func New(ctx context.Context, c config.Config) (*Server, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := c.Validate(); err != nil {
		return nil, err
	}
	if err := c.CheckStorage(); err != nil {
		return nil, err
	}
	locks, err := instancelock.Acquire(c.ConfigDir, c.DataDir, c.StagingDir)
	if err != nil {
		return nil, err
	}
	keepLocks := false
	defer func() {
		if !keepLocks {
			_ = locks.Close()
		}
	}()
	tlsConfig, ca, err := loadTLS(c, time.Now())
	if err != nil {
		return nil, err
	}
	upgradeNote, err := preUpgradeBackup(ctx, c)
	if err != nil {
		return nil, err
	}
	db, err := database.Open(ctx, c.ConfigDir)
	if err != nil {
		return nil, fmt.Errorf("open metadata: %w", err)
	}
	read, err := database.OpenReader(ctx, c.ConfigDir)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("open metadata reader: %w", err)
	}
	id, err := identity.LoadOrCreate(ctx, db)
	if err != nil {
		read.Close()
		db.Close()
		return nil, err
	}
	accounts, err := newAccounts(ctx, db, read, c.ConfigDir, id)
	if err != nil {
		read.Close()
		db.Close()
		return nil, err
	}
	store, err := storage.Open(c.DataDir)
	if err != nil {
		read.Close()
		db.Close()
		return nil, err
	}
	transfers, err := uploads.New(database.NewRepository(db).ReadFrom(read), store, protocol.ID(id.ID), httpapi.Capabilities().Limits, nil, uploads.StoragePolicy{GlobalBytes: c.GlobalBytes, UserBytes: c.UserBytes, MinFreeBytes: c.MinFreeBytes})
	if err != nil {
		store.Close()
		read.Close()
		db.Close()
		return nil, err
	}
	transfers.SetCapacityPaths(map[string]string{"data": c.DataDir, "config": c.ConfigDir, "staging": c.StagingDir})
	logs, err := applog.Open(c.ConfigDir)
	if err != nil {
		store.Close()
		read.Close()
		db.Close()
		return nil, fmt.Errorf("open application logs: %w", err)
	}
	if upgradeNote != "" {
		log.Print(upgradeNote)
		logs.Add("info", upgradeNote)
	}
	logs.Add("info", "Server initialized; metadata and storage ready")
	if count, sample := transfers.ChangedFiles(); count > 0 {
		logs.Add("warn", fmt.Sprintf("%d stored files changed size since upload and no longer match their recorded checksums; they remain downloadable with a warning. Examples: %s", count, strings.Join(sample, ", ")))
	}
	keepLocks = true
	maintenanceCtx, maintenanceCancel := context.WithCancel(context.Background())
	maintenanceDone := make(chan struct{})
	go func() {
		defer close(maintenanceDone)
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-maintenanceCtx.Done():
				return
			case <-ticker.C:
				if err := transfers.Maintain(maintenanceCtx); err != nil && maintenanceCtx.Err() == nil {
					logs.Add("error", "Upload maintenance failed; retrying next minute")
				}
			}
		}
	}()
	return &Server{maintenanceCancel: maintenanceCancel, maintenanceDone: maintenanceDone, logs: logs, db: db, read: read, store: store, locks: locks, tls: httpapi.BindIdentityCertificate(tlsConfig), ca: ca, identity: id, accounts: accounts, transfers: transfers, drainTimeout: shutdownTimeout, requestTimeout: requestTimeout}, nil
}

// newAccounts loads the TOTP protection key before any account request can be
// served. A key is created only while no encrypted secret depends on one; a
// missing key beside retained secrets is a restore fault that stops startup.
func newAccounts(ctx context.Context, db, read *sql.DB, configDir string, id identity.Identity) (*auth.Service, error) {
	repo := database.NewRepository(db).ReadFrom(read)
	retained, err := repo.HasTOTPSecrets(ctx)
	if err != nil {
		return nil, fmt.Errorf("inspect two-factor state: %w", err)
	}
	key, err := twofactor.LoadProtectionKey(configDir, !retained)
	if err != nil {
		return nil, fmt.Errorf("load TOTP protection key (restore totp.key with the database if accounts are enrolled): %w", err)
	}
	protector, err := twofactor.NewSecretProtector(key)
	if err != nil {
		return nil, err
	}
	return auth.New(repo, auth.NewArgon2id(), nil, auth.WithTwoFactor(protocol.ID(id.ID), protector))
}

// Accounts exposes account operations to local operator commands.
func (s *Server) Accounts() *auth.Service { return s.accounts }

// Identity returns public material only; it is not itself proof of trust.
func (s *Server) Identity() identity.Identity { return s.identity }

func (s *Server) Logs() *applog.Store { return s.logs }
func (s *Server) Close() error {
	s.maintenanceCancel()
	<-s.maintenanceDone
	s.logs.Add("info", "Server stopped")
	return errors.Join(s.logs.Close(), s.store.Close(), s.read.Close(), s.db.Close(), s.locks.Close())
}

// Serve owns listener and serves TLS only. Cancellation marks the process
// unready before draining requests. A timeout forcibly closes active requests.
// The instance is intended for a single Serve call.
func (s *Server) Serve(ctx context.Context, listener net.Listener) error {
	return s.serve(ctx, listener, httpapi.New(s.ready, httpapi.WithIdentity(s.signIdentity), httpapi.WithAuthentication(s.accounts), httpapi.WithTransfers(s.transfers), httpapi.WithLogs(s.logs), httpapi.WithCA(s.ca), httpapi.WithRequestTimeout(s.requestTimeout)))
}

func (s *Server) ready(ctx context.Context) error {
	if s.draining.Load() {
		return errors.New("server is draining")
	}
	return s.db.PingContext(ctx)
}

func (s *Server) serve(ctx context.Context, listener net.Listener, handler http.Handler) error {
	httpServer := &http.Server{
		ConnContext: func(ctx context.Context, _ net.Conn) context.Context { return httpapi.IdentityConnectionContext(ctx) },
		Handler:     handler, TLSConfig: s.tls.Clone(),
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: s.requestTimeout,
		WriteTimeout: s.requestTimeout, IdleTimeout: 60 * time.Second,
		MaxHeaderBytes: 16 << 10,
	}
	defer httpServer.Close()
	// ServeTLS takes listener ownership even when the context is already done.
	if err := ctx.Err(); err != nil {
		listener.Close()
		return err
	}
	stopped := make(chan struct{})
	shutdownDone := make(chan error, 1)
	go func() {
		select {
		case <-ctx.Done():
			s.draining.Store(true)
			shutdownCtx, cancel := context.WithTimeout(context.Background(), s.drainTimeout)
			defer cancel()
			shutdownDone <- httpServer.Shutdown(shutdownCtx)
		case <-stopped:
			shutdownDone <- nil
		}
	}()
	err := httpServer.ServeTLS(listener, "", "")
	close(stopped)
	shutdownErr := <-shutdownDone
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("serve HTTPS: %w", err)
	}
	if shutdownErr != nil {
		return fmt.Errorf("drain HTTPS requests: %w", shutdownErr)
	}
	return nil
}

func (s *Server) signIdentity(ctx context.Context, p *protocol.IdentityProof) error {
	return identity.Sign(ctx, s.db, p)
}

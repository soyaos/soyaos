package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/soyaos/soyaos/pkg/auth"
	"github.com/soyaos/soyaos/pkg/kernel"
	"github.com/soyaos/soyaos/pkg/openaicompat"
	"github.com/soyaos/soyaos/pkg/state"
	"github.com/soyaos/soyaos/pkg/store"
)

//go:embed moon-studio
var moonAssets embed.FS

func cmdMoon(args []string) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" {
		fmt.Println("Usage: soya moon start [--listen 127.0.0.1:7474] [--data-dir DIR] [--cloud-auto-connect]")
		fmt.Println("       soya moon run-native --job FILE")
		fmt.Println("       soya moon publish-source --config FILE --pack FILE")
		return nil
	}
	if args[0] == "run-native" {
		return cmdMoonRunNative(args[1:])
	}
	if args[0] == "publish-source" {
		return cmdMoonPublishSource(args[1:])
	}
	if args[0] != "start" {
		return fmt.Errorf("unknown moon command %q", args[0])
	}
	flags := flag.NewFlagSet("moon start", flag.ContinueOnError)
	listen := flags.String("listen", "127.0.0.1:7474", "loopback or private LAN IP and port")
	dir := flags.String("data-dir", filepath.Join(defaultDataDir(), "moon"), "Moon data directory")
	nativeSchedule := flags.String("native-schedule", "", "local JSON configuration for a native schedule")
	cloudAutoConnect := flags.Bool("cloud-auto-connect", false, "connect an already paired Moon to Cloud Studio at startup")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	addr, err := netip.ParseAddrPort(*listen)
	if err != nil || !allowedMoonAddress(addr.Addr()) || flags.NArg() != 0 {
		return errors.New("moon start requires a loopback or private LAN IP and port in --listen")
	}
	envFiles := []string{".env"}
	if executable, err := os.Executable(); err == nil {
		envFiles = append(envFiles, filepath.Join(filepath.Dir(executable), ".env"))
	}
	if err := loadMoonModelEnv(envFiles...); err != nil {
		return err
	}
	if err := os.MkdirAll(*dir, 0o700); err != nil {
		return err
	}
	listener, err := net.Listen("tcp", addr.String())
	if err != nil {
		return err
	}
	defer listener.Close()

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	db, err := openMoonStore(ctx, *dir)
	if err != nil {
		return fmt.Errorf("open Moon PocketBase: %w", err)
	}
	defer db.Close()
	admin, err := moonAdminKey(ctx, db)
	if err != nil {
		return err
	}
	k := kernel.New()
	k.SetStateStore(state.NewBoltStore(db))
	k.Register(kernel.EchoAgent)
	studio := &moonStudio{db: db, kernel: k, admin: admin, dir: *dir}
	{
		scheduleStoreDir := filepath.Join(*dir, "native-schedules")
		if err := os.MkdirAll(scheduleStoreDir, 0o700); err != nil {
			return err
		}
		scheduleStore, err := store.Open(scheduleStoreDir)
		if err != nil {
			return err
		}
		defer scheduleStore.Close()
		if *nativeSchedule != "" {
			studio.nativeSchedule, err = openMoonNativeSchedule(ctx, scheduleStore, *nativeSchedule)
			if err != nil {
				return err
			}
			defer studio.nativeSchedule.close()
		} else {
			studio.production, err = openMoonProductionStudio(ctx, studio, scheduleStore)
			if err != nil {
				return err
			}
			defer studio.production.close()
		}
	}
	if err := studio.restore(ctx); err != nil {
		return err
	}
	studio.sources = openStudioSources(ctx, filepath.Join(*dir, "studio-source"), db)
	defer studio.sources.close()
	if err := studio.startConnector(ctx, *cloudAutoConnect); err != nil {
		return err
	}
	defer studio.closeConnector()

	server := &http.Server{
		Handler:           studio.handler(),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	shutdown := make(chan struct{})
	go func() {
		defer close(shutdown)
		<-ctx.Done()
		grace, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		if server.Shutdown(grace) != nil {
			_ = server.Close()
		}
	}()
	fmt.Printf("Moon Studio: http://%s/\n", listener.Addr())
	fmt.Printf("Admin key: %s\n", admin)
	err = server.Serve(listener)
	cancel()
	<-shutdown
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func moonAdminKey(ctx context.Context, db store.Store) (string, error) {
	key, err := db.Get(ctx, "moon", []byte("admin"))
	if err == nil {
		return string(key), nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return "", err
	}
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	token := auth.KeyPrefix + hex.EncodeToString(raw[:])
	return token, db.Put(ctx, "moon", []byte("admin"), []byte(token))
}

func allowedMoonAddress(addr netip.Addr) bool {
	addr = addr.Unmap()
	return addr.IsValid() && (addr.IsLoopback() || addr.IsPrivate())
}

func allowedMoonHost(hostport string) bool {
	host, _, err := net.SplitHostPort(hostport)
	if err != nil {
		host = strings.Trim(hostport, "[]")
	}
	if host == "localhost" {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && allowedMoonAddress(ip)
}

type moonVerifier string

func (v moonVerifier) Verify(_ context.Context, key string) (auth.Identity, error) {
	if subtle.ConstantTimeCompare([]byte(v), []byte(key)) != 1 {
		return auth.Identity{}, auth.ErrInvalidKey
	}
	return auth.Identity{KeyID: "moon-owner", Subject: "moon-owner", Scopes: []string{"agents:invoke", "agents:list"}}, nil
}

func (s *moonStudio) handler() http.Handler {
	assets, err := fs.Sub(moonAssets, "moon-studio")
	if err != nil {
		panic(err)
	}
	static := http.FileServer(http.FS(assets))
	mux := http.NewServeMux()
	mux.Handle("/v1/", openaicompat.NewServer(s.kernel, moonVerifier(s.admin)).Handler())
	mux.Handle("/moon/api/", s.api())
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		static.ServeHTTP(w, r)
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; object-src 'none'; frame-ancestors 'none'; base-uri 'none'")
		if !allowedMoonHost(r.Host) {
			http.Error(w, "Unknown Moon host", http.StatusBadRequest)
			return
		}
		if origin := r.Header.Get("Origin"); origin != "" && origin != "http://"+r.Host {
			http.Error(w, "Cross-origin request blocked", http.StatusForbidden)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

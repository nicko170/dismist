package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/nicko170/dismist/internal/api"
	"github.com/nicko170/dismist/internal/aptemplate"
	"github.com/nicko170/dismist/internal/controller"
	"github.com/nicko170/dismist/internal/dnsserver"
	"github.com/nicko170/dismist/internal/httpapi"
	"github.com/nicko170/dismist/internal/metrics"
	"github.com/nicko170/dismist/internal/migrate"
	"github.com/nicko170/dismist/internal/model"
	"github.com/nicko170/dismist/internal/protocol"
	"github.com/nicko170/dismist/internal/proxytrust"
)

func main() {
	dnsListen := flag.String("dns-listen", "0.0.0.0:53", "AP DNS UDP/TCP listen address")
	wsListen := flag.String("ws-listen", "0.0.0.0:443", "AP WSS listen address")
	apIP := flag.String("ap-ip", "", "deprecated and ignored: APs are identified by their authenticated ID, never by source address")
	dnsAllow := flag.String("dns-allow", "private", "sources AP-scoped DNS answers: comma-separated prefixes or addresses; \"private\" is loopback, RFC 1918, 100.64.0.0/10, link-local and IPv6 ULA")
	apID := flag.String("ap-id", "", "default AP ID for the UI and legacy AP records")
	controllerIP := flag.String("controller-ip", "", "IPv4 address advertised by AP DNS (auto-detected when one usable address exists)")
	upstream := flag.String("upstream-dns", "1.1.1.1:53", "upstream DNS resolver")
	configPath := flag.String("ap-config", "data/ap-config.json", "AP config template JSON path")
	statePath := flag.String("state", "", "optional legacy state JSON for one-time migration into a new database")
	dbPath := flag.String("db", "data/controller.db", "private bbolt controller database path")
	certPath := flag.String("tls-cert", "data/tls.crt", "AP WSS TLS certificate path")
	keyPath := flag.String("tls-key", "data/tls.key", "AP WSS TLS private key path")
	tlsCheck := flag.Duration("tls-check-interval", time.Minute, "how often to check -tls-cert/-tls-key for a renewed certificate; the daemon exits with status 75 to be restarted with it (0 disables)")
	uiListen := flag.String("ui-listen", "0.0.0.0:8088", "LAN UI and API listen address")
	metricsFlags := registerMetricsFlags(flag.CommandLine)
	uiHost := flag.String("ui-host", "", "optional DNS hostname allowed for the UI and API")
	trustedProxies := flag.String("trusted-proxies", "", "comma-separated CIDRs of reverse proxies whose X-Forwarded-Proto the UI trusts (loopback is always trusted)")
	adminTokenFile := flag.String("admin-token-file", "data/admin.token", "private administrator token file (created if missing)")
	serverName := flag.String("server-name", "mistlocal", "server name in the AP authentication response")
	captureDir := flag.String("capture-telemetry-dir", "", "private directory for a bounded telemetry research capture")
	captureAPFramesDir := flag.String("capture-ap-frames-dir", "", "private directory for bounded authenticated AP frame captures")
	udpProbeAddress := flag.String("udp-probe-address", "", "optional UDP destination advertised to the AP for protocol diagnostics")
	udpProbeSetupFile := flag.String("udp-probe-setup-file", "", "private Mist UDP setup JSON supplying the probe AAD")
	udpProbeSendTest := flag.Bool("udp-probe-send-test", false, "send a padded UDP test message during the local protocol probe")
	udpProbeRekeyDelay := flag.Duration("udp-probe-rekey-delay", 0, "delay AP UDP test until upstream rekey can be relayed")
	apURL := flag.String("ap-url", "", "public WSS URL APs are configured with, e.g. wss://ap.example.com/ws (for onboarding and the System page; empty: APs keep the stock ep-terminator name and reach dismist through its DNS)")
	apCAFile := flag.String("ap-ca-file", "", "PEM bundle of CA certificates APs need to trust the WSS endpoint besides the served chain (default: ca.crt next to -tls-cert, if present)")
	apFeatures := flag.String("ap-features", "", "comma-separated protocol features on by default for every AP (design §5.7); each AP's protocol_features override it (empty: all off)")
	backups := registerBackupFlags(flag.CommandLine)
	notify := registerNotifyFlags(flag.CommandLine)
	acceptLocalFiles := flag.String("migrate-accept-local-files", "", "comma-separated AP IDs whose /rw/etc/mist/ep-control/local_* files the operator accepts, so the schema-2 migration may claim equivalence for them (design §4.7 step 5)")
	legacyUI := flag.Bool("legacy-ui", true, "serve the legacy web app at /legacy/ while the schema-2 migration has not committed (it is never served once typed settings are on)")
	configPush := flag.String("config-push", controller.PushModeReconnect, "how a changed config reaches an AP by default: reconnect (the AP is disconnected and refetches) or notify (ep-config-change, experimental); each AP's protocol_features override it (design §5.6)")
	retainSamples := flag.Duration("retain-samples", model.DefaultRetainSamples, "how long minute samples are kept (hourly rollups are kept 400 days)")
	retainSessions := flag.Duration("retain-sessions", model.DefaultRetainSessions, "how long ended client sessions are kept")
	retainEvents := flag.Duration("retain-events", model.DefaultRetainEvents, "how long AP and client events are kept")
	flag.Parse()
	instruments := metrics.NewInstruments()
	if err := notify.validate(); err != nil {
		log.Fatal(err)
	}
	defaultFeatures, err := controller.ParseFeatures(*apFeatures)
	if err != nil {
		log.Fatalf("-ap-features: %v", err)
	}
	defaultFeatures, err = configPushFeatures(defaultFeatures, *configPush)
	if err != nil {
		log.Fatalf("-config-push: %v", err)
	}
	retention := model.DefaultRetention()
	retention.Samples, retention.Sessions, retention.Events = *retainSamples, *retainSessions, *retainEvents
	startedAt := time.Now().UTC()
	if *apURL != "" {
		if err := httpapi.CheckAPURL(*apURL); err != nil {
			log.Fatalf("-ap-url: %v", err)
		}
	}
	if err := backups.resolve(*dbPath); err != nil {
		log.Fatal(err)
	}
	customAPConfig := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "ap-config" {
			customAPConfig = true
		}
	})
	var interfaceAddresses []net.IP
	if *controllerIP == "" {
		var err error
		interfaceAddresses, err = interfaceIPv4s()
		if err != nil {
			log.Fatalf("discover controller address: %v; set -controller-ip", err)
		}
	}
	advertisedIP, err := selectControllerIP(*controllerIP, interfaceAddresses)
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("AP DNS advertises controller address %s", advertisedIP)
	dnsAllowed, err := dnsserver.ParseAllow(*dnsAllow)
	if err != nil {
		log.Fatalf("-dns-allow: %v", err)
	}
	if *apIP != "" {
		log.Printf("-ap-ip %s is ignored: APs are identified by their authenticated ID and accepted from any address", *apIP)
	}
	proxyPrefixes, err := proxytrust.ParsePrefixes(*trustedProxies)
	if err != nil {
		log.Fatalf("-trusted-proxies: %v", err)
	}
	var udpProbeAAD []byte
	if *udpProbeSetupFile != "" {
		raw, err := os.ReadFile(*udpProbeSetupFile)
		if err != nil {
			log.Fatal(err)
		}
		var setup struct {
			AAD []byte `json:"aad"`
		}
		if err := json.Unmarshal(raw, &setup); err != nil || len(setup.AAD) != 8 {
			log.Fatal("invalid UDP probe setup file")
		}
		udpProbeAAD = setup.AAD
	}
	var captureTelemetry func([]byte)
	if *captureDir != "" {
		var err error
		captureTelemetry, err = newTelemetryCapture(*captureDir, 500)
		if err != nil {
			log.Fatal(err)
		}
	}
	var captureAPFrame func(protocol.Message)
	if *captureAPFramesDir != "" {
		saveFrame, err := newTelemetryCapture(*captureAPFramesDir, 1500)
		if err != nil {
			log.Fatal(err)
		}
		captureAPFrame = func(message protocol.Message) {
			encoded, err := protocol.Encode(message)
			if err == nil {
				saveFrame(encoded)
			}
		}
	}
	base, err := loadAPConfig(*configPath, !customAPConfig)
	if err != nil {
		log.Fatalf("read AP config template %q (-ap-config): %v", *configPath, err)
	}
	certificate, err := tls.LoadX509KeyPair(*certPath, *keyPath)
	if err != nil || len(certificate.Certificate) == 0 {
		log.Fatalf("load AP WSS certificate (-tls-cert %q, -tls-key %q): %v", *certPath, *keyPath, err)
	}
	apCAs, err := loadAPCAs(*apCAFile, *certPath)
	if err != nil {
		log.Fatalf("-ap-ca-file: %v", err)
	}
	store, err := model.OpenBolt(*dbPath, *statePath)
	if err != nil {
		// A database that needs a newer binary exits 78 with the restore
		// instructions (design §4.1 rule 1); nothing was written to it.
		model.ExitIfCompat(err)
		log.Fatalf("open controller database %q (-db): %v", *dbPath, err)
	}
	defer store.Close()

	// Healthz first (design §4.7): the UI listener opens now with only
	// /healthz (200) and /readyz (503 until migrated and the WSS listener is
	// bound), so the startup probe passes while the database migrates. The
	// API, the UI and the AP WSS listener open once the migration has
	// committed or fallen back to legacy mode.
	ready := &readiness{probe: store.Probe}
	startup := &startupHandler{readiness: ready}
	uiListener, err := net.Listen("tcp", *uiListen)
	if err != nil {
		log.Fatal(err)
	}
	uiServer := &http.Server{
		Handler:           instruments.HTTP(proxytrust.Middleware(proxyPrefixes, startup)),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		err := uiServer.Serve(uiListener)
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("UI API listener stopped: %v", err)
		}
	}()
	log.Printf("UI listener on %s (health only until startup completes)", uiListener.Addr())

	if err := importSecretFiles(store); err != nil {
		log.Fatalf("import AP secret files into the database: %v", err)
	}
	migrated, err := migrate.Run(store, migrate.Steps(), migrate.Options{Context: migrate.Context{Template: base, Logf: log.Printf, AcceptLocalFiles: splitList(*acceptLocalFiles)}})
	if err != nil {
		log.Fatalf("database migration: %v", err)
	}
	switch migrated.State.State {
	case migrate.StateLegacy:
		log.Printf("database migration fell back to legacy mode: %s", migrated.State.Reason)
	case migrate.StateCommitted:
		log.Printf("database migration committed: %v", migrated.Ran)
	}
	// The phase-0 baseline H0 (design §4.5, §8.3): recorded once per AP from
	// the raw buckets through the frozen compiler with the runtime template.
	// It only writes meta.h0; no AP config changes.
	if recorded, err := migrate.RecordH0(store, migrate.H0Options{Template: base}); len(recorded) > 0 || err != nil {
		if len(recorded) > 0 {
			log.Printf("recorded the H0 baseline for %v", recorded)
		}
		if err != nil {
			log.Printf("H0 baseline not recorded for some APs: %v", err)
		}
	}
	ready.migrated.Store(true)

	state := store.Snapshot()
	if state.UpdatedAt.IsZero() {
		state.UpdatedAt = time.Now().UTC()
	}
	mutationLock := new(sync.Mutex)
	// The API is built before the registry so the controller's push
	// lifecycle can publish its states on the site streams (design §4.10).
	var operatorAPI *httpapi.Server
	siteOf := siteOfAP(store)
	events := newEventSink(store.Events2(), siteOf, nil)
	eventsCtx, stopEvents := context.WithCancel(context.Background())
	eventsDone := make(chan struct{})
	go func() {
		defer close(eventsDone)
		events.Run(eventsCtx)
	}()
	registryConfig := registryOptions{
		Base:    base,
		CertDER: certificate.Certificate[0], ServerName: *serverName,
		OnTelemetry: captureTelemetry, OnAPFrame: captureAPFrame,
		MutationLock:       mutationLock,
		UDPProbeAddress:    *udpProbeAddress,
		UDPProbeAAD:        udpProbeAAD,
		UDPProbeSendTest:   *udpProbeSendTest,
		UDPProbeRekeyDelay: *udpProbeRekeyDelay,
		APConfig:           store.APConfig(),
		Features:           defaultFeatures,
		Events:             events.Event,
		Status:             newAPStatusSink(store.APStatus()),
		LastKnownVAPs:      lastKnownVAPs(store.APStatus()),
		OnPush: func(event controller.PushEvent) {
			if operatorAPI != nil {
				operatorAPI.PublishPush(api.PushEvent{APID: event.APID, Revision: event.Revision,
					State: api.PushState(event.State), Error: event.Error, Mode: event.Mode})
				switch event.State {
				case controller.PushStateApplied, controller.PushStateRejected, controller.PushStateTimeout:
					at := event.At.UTC()
					operatorAPI.RecordResult(event.APID, event.Revision, api.APState{State: event.State, At: &at, Error: event.Error})
				}
			}
		},
		OnPushModeLearned: func(apID, mode string) {
			if err := store.Update(func(state *model.State) error {
				for index := range state.APs {
					if state.APs[index].ID == apID {
						state.APs[index].PushMode = mode
					}
				}
				return nil
			}); err != nil {
				log.Printf("AP %s: cannot store the learned push mode %q: %v", apID, mode, err)
			}
		},
		PushMode: func(ap model.APRecord) string { return ap.PushMode },
		OnScan:   storeScan(store, siteOf),
	}
	manager, err := prepareAPs(withSecrets(state), registryConfig)
	if err != nil {
		log.Fatal(err)
	}
	if _, ok := manager.Server(*apID); !ok {
		for _, ap := range state.APs {
			if _, ok := manager.Server(ap.ID); ok {
				*apID = ap.ID
				break
			}
		}
	}
	resolver, err := dnsserver.NewResolver(dnsAllowed, "ep-terminator.mistsys.net", advertisedIP, *upstream)
	if err != nil {
		log.Fatal(err)
	}
	registry := newAPRegistry(manager, registryConfig, state)
	service, err := dnsserver.Start(*dnsListen, instruments.DNS(resolver))
	if err != nil {
		log.Fatal(err)
	}
	defer service.Close()
	log.Printf("AP-scoped DNS listening on %s", service.Addr())
	listener, err := net.Listen("tcp", *wsListen)
	if err != nil {
		log.Fatal(err)
	}
	httpServer := &http.Server{
		Handler: manager, ReadHeaderTimeout: 10 * time.Second,
		TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{certificate}},
		ErrorLog:  instruments.TLSErrorLog(log.Writer()),
	}
	go func() {
		err := httpServer.Serve(tls.NewListener(listener, httpServer.TLSConfig))
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("AP WSS listener stopped: %v", err)
		}
	}()
	ready.wssBound.Store(true)
	log.Printf("AP WSS listening on %s", listener.Addr())

	backupScheduler := newBackupScheduler(store, *backups, backupWarning(store))
	builtVersion, builtCommit := buildVersion()
	migrations := newMigrationRunner(store, base, os.TempDir(), splitList(*acceptLocalFiles))
	operatorAPI = httpapi.NewWithManager(store, manager, base, *apID, advertisedIP, *uiHost).UseMutationLock(mutationLock).UseSystem(httpapi.SystemInfo{
		Version: builtVersion, Commit: builtCommit, StartedAt: startedAt, Ready: ready.Ready,
		APURL: *apURL, WSSListen: listener.Addr().String(), Chain: certificate.Certificate, ExtraCAs: apCAs,
		TrustedProxies: splitList(*trustedProxies), DBPath: *dbPath, BackupTempMax: int64(backups.tmpMax),
		Metrics:   systemMetricsView(metricsFlags),
		Backups:   backupScheduler,
		Migration: func() api.MigrationView { return migrationView(store) },
		Retention: retention.Describe(),
	}).UseConfig(withRegistry(apiBackends(store, migrations))).UseCommands(apCommands{manager: manager}).
		UsePushEvents().UseDefaultFeatures(defaultFeatures).UseLegacyUI(*legacyUI)
	uiHandler, err := operatorGate(*adminTokenFile, operatorAPI, gateOptions{tokens: store.Tokens(), sessions: store.Sessions()})
	if err != nil {
		log.Fatalf("initialize administrator access: %v", err)
	}
	startup.SetApp(uiHandler)
	log.Printf("UI API listening on %s", uiListener.Addr())
	metricsServer, err := startMetrics(metricsFlags, metrics.Options{
		Store: store, Manager: manager, StoreSchema: storeSchema(store), CompileStatus: compileStatus(manager),
		Instruments: instruments, Backups: backupMetrics(backupScheduler),
	})
	if err != nil {
		log.Fatalf("start metrics listener: %v", err)
	}
	backupCtx, stopBackups := context.WithCancel(context.Background())
	backupsDone := make(chan struct{})
	go func() {
		defer close(backupsDone)
		backupScheduler.Run(backupCtx)
	}()
	if backups.interval > 0 {
		log.Printf("Scheduled backups every %s into %s (keep %d)", backups.interval, backups.dir, backups.keep)
	}
	log.Printf("Administrator token file: %s", *adminTokenFile)
	backgroundCtx, stopBackground := context.WithCancel(context.Background())
	defer stopBackground()
	go operatorAPI.RunLocateExpiry(backgroundCtx, 15*time.Second)
	go operatorAPI.RunSchedules(backgroundCtx, time.Minute)
	go store.RunRetention(backgroundCtx, retention, model.DefaultRetentionInterval, func(result model.PruneResult, err error) {
		if err != nil {
			log.Printf("history retention: %v", err)
		}
	})
	if notify.url != "" {
		go newNotifier(*notify, store).run(backgroundCtx)
		log.Printf("Webhook notifier posts %s and worse events every %s", notify.minSeverity, notify.interval)
	}
	registryCtx, stopRegistry := context.WithCancel(context.Background())
	registryDone := make(chan struct{})
	go func() {
		defer close(registryDone)
		runAPRegistry(registryCtx, store, registry, 2*time.Second)
	}()
	recordStop := make(chan struct{})
	recordDone := make(chan struct{})
	go func() {
		defer close(recordDone)
		ticker := time.NewTicker(10 * time.Second)
		defer ticker.Stop()
		appliedSeen := map[string]uint64{}
		record := func() {
			current := store.Snapshot()
			for id, control := range manager.Servers() {
				// An AP that applied a revision outside a push (its first
				// fetch after registration or a reconnect) settles that
				// revision's history result too.
				if status := control.Status(); status.Connected && status.AppliedRevision != 0 && status.LastError == "" &&
					appliedSeen[id] != status.AppliedRevision {
					appliedSeen[id] = status.AppliedRevision
					at := status.Applied.At
					if at.IsZero() {
						at = time.Now().UTC()
					}
					operatorAPI.RecordResult(id, status.AppliedRevision, api.APState{State: "applied", At: &at})
				}
				for _, ap := range current.APs {
					if ap.ID != id {
						continue
					}
					observation := makeObservation(ap.SiteID, ap.ID, control.Status(), control.TelemetrySnapshot(), time.Now().UTC())
					if err := store.RecordObservation(observation); err != nil {
						instruments.ObservationError()
						log.Printf("cannot save AP observation: %v", err)
					}
					break
				}
			}
		}
		record()
		for {
			select {
			case <-ticker.C:
				record()
			case <-recordStop:
				return
			}
		}
	}()

	certChanged := make(chan struct{})
	if *tlsCheck > 0 {
		go watchCertificate(*certPath, *keyPath, certificate.Certificate[0], *tlsCheck, certChanged)
	}
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)
	restart := false
	select {
	case <-signals:
	case <-certChanged:
		log.Printf("AP WSS certificate %s changed; exiting with status %d to restart with it", *certPath, exitCertificateChanged)
		restart = true
	}
	stopBackups()
	<-backupsDone
	stopRegistry()
	<-registryDone
	stopEvents()
	<-eventsDone
	close(recordStop)
	<-recordDone
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = httpServer.Shutdown(ctx)
	_ = uiServer.Shutdown(ctx)
	if metricsServer != nil {
		_ = metricsServer.Shutdown(ctx)
	}
	if restart {
		service.Close()
		store.Close()
		os.Exit(exitCertificateChanged)
	}
}

func loadAPConfig(path string, allowBundledFallback bool) ([]byte, error) {
	base, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) && allowBundledFallback {
		return aptemplate.Default(), nil
	}
	return base, err
}

func loadSecret(path string) ([32]byte, error) {
	var secret [32]byte
	info, err := os.Stat(path)
	if err != nil {
		return secret, err
	}
	if info.Mode().Perm()&0o077 != 0 {
		return secret, errors.New("AP secret file must be private")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return secret, err
	}
	if len(raw) != len(secret) {
		return secret, errors.New("AP secret must be exactly 32 bytes")
	}
	copy(secret[:], raw)
	return secret, nil
}

func newTelemetryCapture(dir string, limit uint64) (func([]byte), error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, err
	}
	var count atomic.Uint64
	return func(body []byte) {
		number := count.Add(1)
		if number > limit {
			return
		}
		name := fmt.Sprintf("%d-%06d.bin", time.Now().UnixNano(), number)
		if err := os.WriteFile(filepath.Join(dir, name), body, 0o600); err != nil {
			log.Printf("telemetry capture failed: %v", err)
		}
	}, nil
}

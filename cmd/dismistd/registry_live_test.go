package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nicko170/dismist/internal/controller"
	"github.com/nicko170/dismist/internal/httpapi"
	"github.com/nicko170/dismist/internal/model"
)

func TestRegistryActivationAndSiteMoveKeepNewestSiteConfig(t *testing.T) {
	dir := t.TempDir()
	store, err := model.OpenBolt(filepath.Join(dir, "controller.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.Update(func(state *model.State) error {
		state.Sites = []model.Site{{ID: "site-a", Name: "A"}, {ID: "site-b", Name: "B"}}
		state.APs = []model.APRecord{{ID: "ap-a", SiteID: "site-a", Secret: bytes.Repeat([]byte{7}, 32)}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	manager := controller.NewManager()
	base := []byte(`{"WLANs":[{"Auth":{"Type":"psk"}}]}`)
	mutationLock := new(sync.Mutex)
	registry := newAPRegistry(manager, registryOptions{
		Base: base, CertDER: []byte{1}, MutationLock: mutationLock,
	}, model.State{})
	handler := httpapi.NewWithManager(store, manager, base, "ap-a", "*").UseMutationLock(mutationLock)
	if err := registry.reconcileCurrent(store); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPut, "/api/aps/ap-a/site", strings.NewReader(`{"site_id":"site-b"}`))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("site move: %d %s", response.Code, response.Body.String())
	}
	if err := registry.reconcileCurrent(store); err != nil {
		t.Fatal(err)
	}
	server, ok := manager.Server("ap-a")
	if !ok {
		t.Fatal("AP was not registered")
	}
	config, revision := server.ConfigSnapshot()
	var applied struct {
		SiteID string `json:"SiteID"`
	}
	if err := json.Unmarshal(config, &applied); err != nil {
		t.Fatal(err)
	}
	if applied.SiteID != "site-b" || revision != store.Snapshot().APs[0].ConfigRevision {
		t.Fatalf("registered AP retained stale site config: site=%q revision=%d", applied.SiteID, revision)
	}
}

func TestReconcileActivatesPersistedAPAndWithdrawsIt(t *testing.T) {
	dir := t.TempDir()
	store, err := model.OpenBolt(filepath.Join(dir, "controller.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	secretPath := filepath.Join(dir, "ap-secret.bin")
	if err := os.WriteFile(secretPath, bytes.Repeat([]byte{7}, 32), 0o600); err != nil {
		t.Fatal(err)
	}
	manager := controller.NewManager()
	registry := newAPRegistry(manager, registryOptions{
		Base: []byte(`{"WLANs":[{"Auth":{"Type":"psk"}}]}`), CertDER: []byte{1},
	}, store.Snapshot())
	if err := store.Update(func(state *model.State) error {
		state.Sites = []model.Site{{ID: "office", Name: "Office"}}
		state.APs = []model.APRecord{{ID: "ap-one", SiteID: "office", Secret: mustReadSecret(t, secretPath)}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := registry.reconcile(store.Snapshot()); err != nil {
		t.Fatal(err)
	}
	first, ok := manager.Server("ap-one")
	if !ok || first == nil {
		t.Fatal("newly persisted AP was not registered")
	}
	assertRegistered(t, manager, "ap-one", true)

	if err := store.Update(func(state *model.State) error {
		state.APs[0].Name = "Renamed"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := registry.reconcile(store.Snapshot()); err != nil {
		t.Fatal(err)
	}
	if current, _ := manager.Server("ap-one"); current != first {
		t.Fatal("config-only change replaced the AP session")
	}

	// A stored pre-1.1 source pin is not part of the registration: editing
	// it must not touch the session. A new secret must replace it.
	if err := store.Update(func(state *model.State) error {
		state.APs[0].LegacySourcePin = "203.0.113.247"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := registry.reconcile(store.Snapshot()); err != nil {
		t.Fatal(err)
	}
	if current, _ := manager.Server("ap-one"); current != first {
		t.Fatal("a stored legacy source pin replaced the AP session")
	}
	if err := store.Update(func(state *model.State) error {
		state.APs[0].Secret = bytes.Repeat([]byte{8}, 32)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := registry.reconcile(store.Snapshot()); err != nil {
		t.Fatal(err)
	}
	if current, _ := manager.Server("ap-one"); current == first {
		t.Fatal("a new secret kept the old AP session")
	}
	assertRegistered(t, manager, "ap-one", true)

	if err := store.Update(func(state *model.State) error {
		state.APs = nil
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := registry.reconcile(store.Snapshot()); err != nil {
		t.Fatal(err)
	}
	if _, ok := manager.Server("ap-one"); ok {
		t.Fatal("removed AP retained a control session")
	}
	assertRegistered(t, manager, "ap-one", false)
}

func TestAPRegistryPollsPersistedAPs(t *testing.T) {
	dir := t.TempDir()
	store, err := model.OpenBolt(filepath.Join(dir, "controller.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	secretPath := filepath.Join(dir, "secret.bin")
	if err := os.WriteFile(secretPath, bytes.Repeat([]byte{5}, 32), 0o600); err != nil {
		t.Fatal(err)
	}
	manager := controller.NewManager()
	registry := newAPRegistry(manager, registryOptions{
		Base: []byte(`{"WLANs":[{"Auth":{"Type":"psk"}}]}`), CertDER: []byte{1},
	}, store.Snapshot())
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		runAPRegistry(ctx, store, registry, 10*time.Millisecond)
	}()
	t.Cleanup(func() { cancel(); <-done })
	if err := store.Update(func(state *model.State) error {
		state.Sites = []model.Site{{ID: "office", Name: "Office"}}
		state.APs = []model.APRecord{{ID: "ap-new", SiteID: "office", Secret: mustReadSecret(t, secretPath)}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	deadline := time.After(2 * time.Second)
	for {
		if _, ok := manager.Server("ap-new"); ok {
			assertRegistered(t, manager, "ap-new", true)
			return
		}
		select {
		case <-deadline:
			t.Fatal("persisted AP was not registered by periodic reconciliation")
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func TestReconcileWaitsForSiteAssignment(t *testing.T) {
	dir := t.TempDir()
	secretPath := filepath.Join(dir, "secret.bin")
	if err := os.WriteFile(secretPath, bytes.Repeat([]byte{1}, 32), 0o600); err != nil {
		t.Fatal(err)
	}
	manager := controller.NewManager()
	registry := newAPRegistry(manager, registryOptions{
		Base: []byte(`{"WLANs":[{"Auth":{"Type":"psk"}}]}`), CertDER: []byte{1},
	}, model.State{})
	state := model.State{
		Sites: []model.Site{{ID: "office", Name: "Office"}},
		APs:   []model.APRecord{{ID: "ap-pending", Secret: mustReadSecret(t, secretPath)}},
	}
	if err := registry.reconcile(state); err != nil {
		t.Fatalf("unassigned AP caused an error: %v", err)
	}
	assertRegistered(t, manager, "ap-pending", false)
	state.APs[0].SiteID = "office"
	if err := registry.reconcile(state); err != nil {
		t.Fatal(err)
	}
	assertRegistered(t, manager, "ap-pending", true)
}

func TestReconcileInvalidNewAPKeepsExistingSession(t *testing.T) {
	dir := t.TempDir()
	secretPath := filepath.Join(dir, "good-secret.bin")
	if err := os.WriteFile(secretPath, bytes.Repeat([]byte{4}, 32), 0o600); err != nil {
		t.Fatal(err)
	}
	state := model.State{
		Sites: []model.Site{{ID: "office", Name: "Office"}},
		APs:   []model.APRecord{{ID: "ap-good", SiteID: "office", Secret: mustReadSecret(t, secretPath)}},
	}
	options := registryOptions{Base: []byte(`{"WLANs":[{"Auth":{"Type":"psk"}}]}`), CertDER: []byte{1}}
	manager, err := prepareAPs(state, options)
	if err != nil {
		t.Fatal(err)
	}
	registry := newAPRegistry(manager, options, state)
	good, _ := manager.Server("ap-good")
	state.APs = append(state.APs, model.APRecord{
		ID: "ap-bad", SiteID: "office", SecretFile: filepath.Join(dir, "missing.bin"),
	})
	// Design §4.4: an AP without a secret is skipped (an attention item in
	// the UI), never a registry failure.
	if err := registry.reconcile(state); err != nil {
		t.Fatalf("AP without a secret failed the registry: %v", err)
	}
	if current, _ := manager.Server("ap-good"); current != good {
		t.Fatal("unrelated invalid AP replaced the existing session")
	}
	assertRegistered(t, manager, "ap-good", true)
	assertRegistered(t, manager, "ap-bad", false)
}

// assertRegistered checks whether an AP has a control session. Sessions are
// keyed by the authenticated AP ID alone.
func assertRegistered(t *testing.T, manager *controller.Manager, id string, want bool) {
	t.Helper()
	if _, ok := manager.Server(id); ok != want {
		t.Fatalf("AP %s registered = %t, want %t", id, ok, want)
	}
}

func mustReadSecret(t *testing.T, path string) []byte {
	t.Helper()
	secret, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return secret
}

package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/nicko170/dismist/internal/controller"
	"github.com/nicko170/dismist/internal/model"
)

// apBinding is what an AP's registration depends on. APs are identified by
// their authenticated hello ID and secret, never by source address.
type apBinding struct {
	secret string
}

type apRegistry struct {
	manager      *controller.Manager
	options      registryOptions
	active       map[string]apBinding
	mutationLock *sync.Mutex
	// refused holds bindings whose control session could not be built, so
	// they are not rebuilt every tick; a changed binding is tried again.
	refused map[string]apBinding
	// noSecret holds APs skipped for a missing secret (logged once).
	noSecret map[string]bool
}

func newAPRegistry(manager *controller.Manager, options registryOptions, initial model.State) *apRegistry {
	registry := &apRegistry{
		manager: manager, options: options,
		active: make(map[string]apBinding), mutationLock: options.MutationLock,
		refused: make(map[string]apBinding), noSecret: make(map[string]bool),
	}
	if registry.mutationLock == nil {
		registry.mutationLock = new(sync.Mutex)
	}
	for _, ap := range initial.APs {
		if _, ok := manager.Server(ap.ID); ok {
			registry.active[ap.ID] = bindingForAP(ap)
		} else if ap.SiteID != "" && len(ap.Secret) != model.SecretSize {
			registry.noSecret[ap.ID] = true // prepareAPs already logged it
		}
	}
	return registry
}

// reconcileCurrent takes the shared mutation lock before reading state, so a
// concurrent site edit or AP move cannot commit between AP preparation and
// activation. The HTTP API uses the same lock for configuration mutations.
func (r *apRegistry) reconcileCurrent(store model.StateStore) error {
	r.mutationLock.Lock()
	defer r.mutationLock.Unlock()
	return r.reconcile(store.Snapshot())
}

func bindingForAP(ap model.APRecord) apBinding {
	return apBinding{secret: string(ap.Secret)}
}

// reconcile applies registration changes, and each AP's protocol feature
// switches, which take effect on the AP's next frame. The HTTP API updates
// existing AP configs with SetConfig, so replacing their sessions here
// would disconnect APs for ordinary site or WLAN edits. Each AP is handled
// on its own: one that cannot be served never stops another.
func (r *apRegistry) reconcile(state model.State) error {
	desired := make(map[string]apBinding, len(state.APs))
	missingSecret := make(map[string]bool)
	for _, ap := range state.APs {
		if ap.SiteID == "" {
			continue
		}
		if len(ap.Secret) != model.SecretSize {
			missingSecret[ap.ID] = true
			if !r.noSecret[ap.ID] {
				log.Printf("AP %s is not served: %v", ap.ID, errNoSecret)
			}
			continue
		}
		desired[ap.ID] = bindingForAP(ap)
	}
	r.noSecret = missingSecret
	for id, binding := range r.refused {
		if desired[id] != binding {
			delete(r.refused, id)
		}
	}
	defer r.syncFeatures(state)
	// Withdraw stale registrations before adding new ones.
	for id, active := range r.active {
		if desired[id] == active {
			continue
		}
		r.manager.Remove(id)
		delete(r.active, id)
		log.Printf("AP %s registration withdrawn", id)
	}
	var failures []error
	for _, ap := range state.APs {
		binding, wanted := desired[ap.ID]
		if !wanted || r.active[ap.ID] == binding {
			continue
		}
		if refused, found := r.refused[ap.ID]; found && refused == binding {
			continue
		}
		one := state
		one.APs = []model.APRecord{ap}
		prepared, err := prepareAPs(one, r.options)
		if err != nil {
			failures = append(failures, fmt.Errorf("AP %s: %w", ap.ID, err))
			continue
		}
		server, ok := prepared.Server(ap.ID)
		if !ok {
			// prepareAPs logged why; retry only when the binding changes.
			r.refused[ap.ID] = binding
			continue
		}
		if err := r.manager.Register(ap.ID, server); err != nil {
			failures = append(failures, fmt.Errorf("AP %s: %w", ap.ID, err))
			continue
		}
		r.active[ap.ID] = binding
		log.Printf("AP %s registered", ap.ID)
	}
	return errors.Join(failures...)
}

// syncFeatures applies each registered AP's protocol features (the daemon
// default overridden by the AP's stored protocol_features) and its locate
// expiry, which take effect without a reconnect.
func (r *apRegistry) syncFeatures(state model.State) {
	for _, ap := range state.APs {
		if _, active := r.active[ap.ID]; !active {
			continue
		}
		if server, ok := r.manager.Server(ap.ID); ok {
			server.SetFeatures(controller.ResolveFeatures(r.options.Features, ap.Features))
			if r.options.LocateUntil != nil {
				server.SetLocateUntil(r.options.LocateUntil(ap))
			}
		}
	}
}

func runAPRegistry(ctx context.Context, store model.StateStore, registry *apRegistry, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	lastError := ""
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			err := registry.reconcileCurrent(store)
			if err == nil {
				lastError = ""
			} else if err.Error() != lastError {
				lastError = err.Error()
				log.Printf("AP registry reconciliation: %v", err)
			}
		}
	}
}

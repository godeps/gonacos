package config

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"sync"

	"github.com/godeps/gonacos/pkg/store"
)

// stateBinding is separate from the business state so installing a committed
// snapshot never replaces locks, callbacks, or listener registrations.
type stateBinding struct {
	mu       sync.RWMutex
	writeMu  stateWriteLock
	backend  store.StateStore
	revision uint64            // protected by Service.mu
	digest   [sha256.Size]byte // protected by Service.mu
	loaded   bool              // protected by Service.mu
}

// stateWriteLock preserves local write ordering without making a canceled
// request wait for another request's backend I/O. Its zero value is ready to use.
type stateWriteLock struct {
	once sync.Once
	held chan struct{}
}

func (m *stateWriteLock) Lock(ctx context.Context) error {
	m.once.Do(func() { m.held = make(chan struct{}, 1) })
	select {
	case m.held <- struct{}{}:
		if err := ctx.Err(); err != nil {
			m.Unlock()
			return err
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *stateWriteLock) Unlock() { <-m.held }

type stateAccessError struct {
	op    string
	cause error
}

func (e *stateAccessError) Error() string {
	return store.ErrStateUnavailable.Error() + ": config " + e.op
}
func (e *stateAccessError) Unwrap() []error {
	return []error{store.ErrStateUnavailable, e.cause}
}

func stateFailure(op string, err error) error {
	return &stateAccessError{op: op, cause: err}
}

func checkConfigContext(ctx context.Context) error {
	if ctx == nil {
		return stateFailure("context", errors.New("context is required"))
	}
	if err := ctx.Err(); err != nil {
		return stateFailure("context", err)
	}
	return nil
}

func newMemoryService() *Service {
	return &Service{
		nextID: 1, nextHistoryID: 1,
		items: make(map[key]Item), betaItems: make(map[grayKey]BetaItem),
		capacity: make(map[key]Capacity),
	}
}

func (s *Service) stateStore() store.StateStore {
	s.state.mu.RLock()
	defer s.state.mu.RUnlock()
	return s.state.backend
}

// AttachStateStore attaches an authoritative state store before serving requests.
// Initialize seeds an absent store from the current state; otherwise an absent
// store is an error. Existing stored state always wins over the supplied seed.
func (s *Service) AttachStateStore(ctx context.Context, backend store.StateStore, initialize bool) error {
	if err := checkConfigContext(ctx); err != nil {
		return err
	}
	if backend == nil {
		return stateFailure("attach", errors.New("nil state store"))
	}
	if err := s.state.writeMu.Lock(ctx); err != nil {
		return stateFailure("acquire write lock", err)
	}
	defer s.state.writeMu.Unlock()
	if err := checkConfigContext(ctx); err != nil {
		return err
	}
	if s.stateStore() != nil {
		return stateFailure("attach", errors.New("state store already attached"))
	}
	var committed store.State
	var err error
	if initialize {
		seed, snapshotErr := s.snapshotMemory()
		if snapshotErr != nil {
			return stateFailure("initialize", snapshotErr)
		}
		raw, marshalErr := json.Marshal(seed)
		if marshalErr != nil {
			return stateFailure("initialize", marshalErr)
		}
		committed, err = backend.Initialize(ctx, raw)
	} else {
		committed, err = backend.Load(ctx)
	}
	if err != nil {
		return stateFailure("attach", err)
	}
	snap, err := decodeCommittedState(committed)
	if err != nil {
		return err
	}
	if _, err := s.installCommitted(committed, snap); err != nil {
		return err
	}
	s.state.mu.Lock()
	s.state.backend = backend
	s.state.mu.Unlock()
	return nil
}

// RefreshState loads the latest committed state. Delayed loads cannot replace a
// newer local revision. Notifications describe changes in committed state only.
func (s *Service) RefreshState(ctx context.Context) error {
	if err := checkConfigContext(ctx); err != nil {
		return err
	}
	backend := s.stateStore()
	if backend == nil {
		return nil
	}
	observed := s.currentStateVersion()
	committed, err := backend.Load(ctx)
	if err != nil {
		return stateFailure("load", err)
	}
	if err := validateStateVersion(committed, observed); err != nil {
		return err
	}
	snap, err := decodeCommittedState(committed)
	if err != nil {
		return err
	}
	changes, err := s.installCommitted(committed, snap)
	if err != nil {
		return err
	}
	s.emitStateChanges(changes, false)
	return nil
}

func decodeCommittedState(committed store.State) (configSnapshot, error) {
	if committed.Revision == 0 {
		return configSnapshot{}, stateFailure("decode", store.ErrStateCorrupt)
	}
	snap, err := decodeSnapshotJSON(committed.Data)
	if err != nil {
		return configSnapshot{}, stateFailure("decode", err)
	}
	return snap, nil
}

// updateStateContext runs business logic on a private service. CAS retries recreate
// all candidate state and never invoke the live service's callbacks.
func (s *Service) updateStateContext(ctx context.Context, change func(*Service) error) error {
	if err := checkConfigContext(ctx); err != nil {
		return err
	}
	if err := s.state.writeMu.Lock(ctx); err != nil {
		return stateFailure("acquire write lock", err)
	}
	if err := checkConfigContext(ctx); err != nil {
		s.state.writeMu.Unlock()
		return err
	}
	backend := s.stateStore()
	if backend == nil {
		// Used by new atomic batch APIs in the in-memory service.
		s.mu.Lock()
		candidate := s.copyMemoryLocked()
		err := change(candidate)
		if err == nil {
			err = checkConfigContext(ctx)
		}
		if err != nil {
			s.mu.Unlock()
			s.state.writeMu.Unlock()
			return err
		}
		changes := diffConfigState(s.items, s.betaItems, candidate.items, candidate.betaItems)
		s.replaceMemoryLocked(candidate)
		s.mu.Unlock()
		s.state.writeMu.Unlock()
		s.emitStateChanges(changes, true)
		return nil
	}

	var businessErr error
	observed := s.currentStateVersion()
	committed, err := backend.Update(ctx, func(current store.State) (json.RawMessage, error) {
		businessErr = nil
		// A backend rollback must not turn a later write into a successful
		// overwrite of an already acknowledged revision.
		observed = s.currentStateVersion()
		if err := validateStateVersion(current, observed); err != nil {
			return nil, err
		}
		snap, err := decodeCommittedState(current)
		if err != nil {
			return nil, err
		}
		candidate := newMemoryService()
		candidate.applySnapshotLocked(snap)
		if err := change(candidate); err != nil {
			businessErr = err
			return nil, err
		}
		snapshot, err := candidate.snapshotMemory()
		if err != nil {
			return nil, stateFailure("encode", err)
		}
		raw, err := json.Marshal(snapshot)
		if err != nil {
			return nil, stateFailure("encode", err)
		}
		return raw, nil
	})
	if err != nil {
		s.state.writeMu.Unlock()
		if businessErr != nil && errors.Is(err, businessErr) {
			return businessErr
		}
		return stateFailure("update", err)
	}
	if err := validateStateVersion(committed, observed); err != nil {
		s.state.writeMu.Unlock()
		return err
	}
	snap, err := decodeCommittedState(committed)
	if err != nil {
		s.state.writeMu.Unlock()
		return err
	}
	changes, err := s.installCommitted(committed, snap)
	s.state.writeMu.Unlock()
	if err != nil {
		return err
	}
	s.emitStateChanges(changes, true)
	return nil
}

func (s *Service) copyMemoryLocked() *Service {
	candidate := newMemoryService()
	candidate.nextID, candidate.nextHistoryID = s.nextID, s.nextHistoryID
	for k, v := range s.items {
		candidate.items[k] = v
	}
	for k, v := range s.betaItems {
		candidate.betaItems[k] = v
	}
	for k, v := range s.capacity {
		candidate.capacity[k] = v
	}
	candidate.history = append([]HistoryItem(nil), s.history...)
	return candidate
}

func (s *Service) replaceMemoryLocked(candidate *Service) {
	s.items, s.betaItems, s.history = candidate.items, candidate.betaItems, candidate.history
	s.nextID, s.nextHistoryID, s.capacity = candidate.nextID, candidate.nextHistoryID, candidate.capacity
}

type configStateVersion struct {
	revision uint64
	digest   [sha256.Size]byte
	loaded   bool
}

func (s *Service) currentStateVersion() configStateVersion {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return configStateVersion{s.state.revision, s.state.digest, s.state.loaded}
}

func validateStateVersion(committed store.State, observed configStateVersion) error {
	if !observed.loaded {
		return nil
	}
	if committed.Revision < observed.revision ||
		(committed.Revision == observed.revision && sha256.Sum256(committed.Data) != observed.digest) {
		return stateFailure("state revision regressed or changed", store.ErrStateCorrupt)
	}
	return nil
}

func (s *Service) installCommitted(committed store.State, snap configSnapshot) ([]stateChange, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	digest := sha256.Sum256(committed.Data)
	if s.state.loaded {
		if committed.Revision == s.state.revision && digest != s.state.digest {
			return nil, stateFailure("state revision changed", store.ErrStateCorrupt)
		}
		if committed.Revision <= s.state.revision {
			// Refresh already checked against the version observed before
			// Load. Only a result overtaken while it was in flight gets here.
			return nil, nil
		}
	}
	candidate := newMemoryService()
	candidate.applySnapshotLocked(snap)
	changes := diffConfigState(s.items, s.betaItems, candidate.items, candidate.betaItems)
	s.replaceMemoryLocked(candidate)
	s.state.revision, s.state.digest, s.state.loaded = committed.Revision, digest, true
	return changes, nil
}

type stateChange struct {
	key     key
	action  string
	payload any
}

func itemPublishRequest(item Item) PublishRequest {
	return PublishRequest{
		NamespaceID: item.NamespaceID, GroupName: item.GroupName, DataID: item.DataID,
		Content: item.Content, Type: item.Type, Desc: item.Desc, ConfigTags: item.ConfigTags,
		AppName: item.AppName, SrcUser: item.CreateUser, EncryptedDataKey: item.EncryptedDataKey,
	}
}

func diffConfigState(before map[key]Item, beforeGray map[grayKey]BetaItem, after map[key]Item, afterGray map[grayKey]BetaItem) []stateChange {
	var changes []stateChange
	for k, item := range after {
		if old, exists := before[k]; exists && old == item {
			continue
		}
		changes = append(changes, stateChange{k, "publish", itemPublishRequest(item)})
	}
	for k := range before {
		if _, exists := after[k]; !exists {
			changes = append(changes, stateChange{k, "delete", map[string]string{
				"namespaceId": k.namespaceID, "groupName": k.groupName, "dataId": k.dataID,
			}})
		}
	}
	for k, item := range afterGray {
		if old, exists := beforeGray[k]; exists && old == item {
			continue
		}
		changes = append(changes, stateChange{
			key{k.namespaceID, k.groupName, k.dataID}, "publishGray",
			GrayRequest{PublishRequest: itemPublishRequest(item.Item), GrayName: item.GrayName, GrayRule: item.GrayRule},
		})
	}
	for k := range beforeGray {
		if _, exists := afterGray[k]; !exists {
			changes = append(changes, stateChange{
				key{k.namespaceID, k.groupName, k.dataID}, "deleteGray",
				map[string]string{"namespaceId": k.namespaceID, "groupName": k.groupName, "dataId": k.dataID, "grayName": k.grayName},
			})
		}
	}
	sort.Slice(changes, func(i, j int) bool {
		a, b := changes[i], changes[j]
		if a.key.namespaceID != b.key.namespaceID {
			return a.key.namespaceID < b.key.namespaceID
		}
		if a.key.groupName != b.key.groupName {
			return a.key.groupName < b.key.groupName
		}
		if a.key.dataID != b.key.dataID {
			return a.key.dataID < b.key.dataID
		}
		return a.action < b.action
	})
	return changes
}

func (s *Service) emitStateChanges(changes []stateChange, broadcast bool) {
	notified := make(map[key]struct{}, len(changes))
	for _, change := range changes {
		if broadcast {
			s.notifySync(change.action, change.payload)
		}
		if _, sent := notified[change.key]; sent {
			continue
		}
		notified[change.key] = struct{}{}
		s.notifyPush(change.key.namespaceID, change.key.groupName, change.key.dataID)
	}
}

// PublishBatch commits all entries together. Validation or storage failure
// leaves the previously committed batch unchanged.
func (s *Service) PublishBatch(requests []PublishRequest) error {
	return s.PublishBatchContext(context.Background(), requests)
}

// PublishBatchContext is the context-aware version of PublishBatch.
func (s *Service) PublishBatchContext(ctx context.Context, requests []PublishRequest) error {
	if err := checkConfigContext(ctx); err != nil {
		return err
	}
	if len(requests) == 0 {
		return ErrImportDataEmpty
	}
	return s.updateStateContext(ctx, func(candidate *Service) error {
		for _, req := range requests {
			if err := candidate.Publish(req); err != nil {
				return err
			}
		}
		return nil
	})
}

// The Strict methods refresh authoritative state and report storage failures.
// Their existing no-error counterparts are cached views for compatibility.
func (s *Service) BatchListenStrict(ip string, contexts []ConfigListenContext) ([]ChangedConfig, error) {
	return s.BatchListenStrictContext(context.Background(), ip, contexts)
}

// BatchListenStrictContext is the context-aware version of BatchListenStrict.
func (s *Service) BatchListenStrictContext(ctx context.Context, ip string, contexts []ConfigListenContext) ([]ChangedConfig, error) {
	if err := checkConfigContext(ctx); err != nil {
		return nil, err
	}
	if err := s.RefreshState(ctx); err != nil {
		return nil, err
	}
	return s.BatchListen(ip, contexts), nil
}

func (s *Service) ListGrayStrict(namespaceID, groupName, dataID, grayName string) ([]BetaItem, error) {
	return s.ListGrayStrictContext(context.Background(), namespaceID, groupName, dataID, grayName)
}

// ListGrayStrictContext is the context-aware version of ListGrayStrict.
func (s *Service) ListGrayStrictContext(ctx context.Context, namespaceID, groupName, dataID, grayName string) ([]BetaItem, error) {
	if err := checkConfigContext(ctx); err != nil {
		return nil, err
	}
	if err := s.RefreshState(ctx); err != nil {
		return nil, err
	}
	return s.ListGray(namespaceID, groupName, dataID, grayName), nil
}

func (s *Service) ListBetaStrict(namespaceID string) ([]BetaItem, error) {
	return s.ListBetaStrictContext(context.Background(), namespaceID)
}

// ListBetaStrictContext is the context-aware version of ListBetaStrict.
func (s *Service) ListBetaStrictContext(ctx context.Context, namespaceID string) ([]BetaItem, error) {
	if err := checkConfigContext(ctx); err != nil {
		return nil, err
	}
	if err := s.RefreshState(ctx); err != nil {
		return nil, err
	}
	return s.ListBeta(namespaceID), nil
}

func (s *Service) CountByNamespaceStrict(namespaceID string) (int, error) {
	return s.CountByNamespaceStrictContext(context.Background(), namespaceID)
}

// CountByNamespaceStrictContext is the context-aware version of CountByNamespaceStrict.
func (s *Service) CountByNamespaceStrictContext(ctx context.Context, namespaceID string) (int, error) {
	if err := checkConfigContext(ctx); err != nil {
		return 0, err
	}
	if err := s.RefreshState(ctx); err != nil {
		return 0, err
	}
	return s.CountByNamespace(namespaceID), nil
}

func (s *Service) CountAllByNamespaceStrict() (map[string]int, error) {
	return s.CountAllByNamespaceStrictContext(context.Background())
}

// CountAllByNamespaceStrictContext is the context-aware version of CountAllByNamespaceStrict.
func (s *Service) CountAllByNamespaceStrictContext(ctx context.Context) (map[string]int, error) {
	if err := checkConfigContext(ctx); err != nil {
		return nil, err
	}
	if err := s.RefreshState(ctx); err != nil {
		return nil, err
	}
	return s.CountAllByNamespace(), nil
}

func (s *Service) ClientMetricsStrict(ip, namespaceID, groupName, dataID string) (map[string]any, error) {
	return s.ClientMetricsStrictContext(context.Background(), ip, namespaceID, groupName, dataID)
}

// ClientMetricsStrictContext is the context-aware version of ClientMetricsStrict.
func (s *Service) ClientMetricsStrictContext(ctx context.Context, ip, namespaceID, groupName, dataID string) (map[string]any, error) {
	if err := checkConfigContext(ctx); err != nil {
		return nil, err
	}
	if err := s.RefreshState(ctx); err != nil {
		return nil, err
	}
	return s.ClientMetrics(ip, namespaceID, groupName, dataID), nil
}

func (s *Service) ClusterClientMetricsStrict(ip, namespaceID, groupName, dataID string) (map[string]any, error) {
	return s.ClusterClientMetricsStrictContext(context.Background(), ip, namespaceID, groupName, dataID)
}

// ClusterClientMetricsStrictContext is the context-aware version of ClusterClientMetricsStrict.
func (s *Service) ClusterClientMetricsStrictContext(ctx context.Context, ip, namespaceID, groupName, dataID string) (map[string]any, error) {
	if err := checkConfigContext(ctx); err != nil {
		return nil, err
	}
	if err := s.RefreshState(ctx); err != nil {
		return nil, err
	}
	return s.ClusterClientMetrics(ip, namespaceID, groupName, dataID), nil
}

// ValidateSnapshot validates without changing live or persistent state.
func (s *Service) ValidateSnapshot(data any) error {
	_, err := snapshotFromValue(data)
	return err
}

func snapshotFromValue(data any) (configSnapshot, error) {
	switch data.(type) {
	case map[string]any, configSnapshot:
	default:
		return configSnapshot{}, errConfigSnapshotShape
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return configSnapshot{}, errConfigSnapshotShape
	}
	return decodeSnapshotJSON(raw)
}

func decodeSnapshotJSON(raw []byte) (configSnapshot, error) {
	var snap configSnapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return configSnapshot{}, errConfigSnapshotShape
	}
	if snap.NextID < 1 || snap.NextHistoryID < 1 {
		return configSnapshot{}, errConfigSnapshotShape
	}
	seenIDs := make(map[int64]bool, len(snap.Items)+len(snap.BetaItems))
	validItemID := func(item Item) bool {
		id, err := strconv.ParseInt(item.ID, 10, 64)
		if err != nil || id < 1 || id >= snap.NextID || seenIDs[id] {
			return false
		}
		seenIDs[id] = true
		return true
	}
	seen := make(map[key]bool, len(snap.Items))
	for _, item := range snap.Items {
		k := key{item.NamespaceID, item.GroupName, item.DataID}
		if validateIdentity(k.namespaceID, k.groupName, k.dataID) != nil || seen[k] || !validItemID(item) {
			return configSnapshot{}, errConfigSnapshotShape
		}
		seen[k] = true
	}
	seenGray := make(map[grayKey]bool, len(snap.BetaItems))
	for _, item := range snap.BetaItems {
		k := grayKey{item.NamespaceID, item.GroupName, item.DataID, item.GrayName}
		if validateIdentity(k.namespaceID, k.groupName, k.dataID) != nil || item.GrayName == "" || seenGray[k] || !validItemID(item.Item) {
			return configSnapshot{}, errConfigSnapshotShape
		}
		seenGray[k] = true
	}
	seenHistory := make(map[int64]bool, len(snap.History))
	for _, item := range snap.History {
		if validateIdentity(item.NamespaceID, item.GroupName, item.DataID) != nil || item.ID < 1 || item.ID >= snap.NextHistoryID || seenHistory[item.ID] {
			return configSnapshot{}, errConfigSnapshotShape
		}
		seenHistory[item.ID] = true
	}
	seenCapacity := make(map[key]bool, len(snap.Capacities))
	for _, capacity := range snap.Capacities {
		k := key{capacity.NamespaceID, capacity.GroupName, ""}
		if !validNamespace(k.namespaceID) || k.groupName == "" || seenCapacity[k] {
			return configSnapshot{}, errConfigSnapshotShape
		}
		seenCapacity[k] = true
	}
	return snap, nil
}

func (s *Service) applySnapshotLocked(snap configSnapshot) {
	s.items = make(map[key]Item, len(snap.Items))
	s.betaItems = make(map[grayKey]BetaItem, len(snap.BetaItems))
	s.capacity = make(map[key]Capacity, len(snap.Capacities))
	s.history = append([]HistoryItem(nil), snap.History...)
	s.nextID, s.nextHistoryID = snap.NextID, snap.NextHistoryID
	for _, item := range snap.Items {
		s.items[key{item.NamespaceID, item.GroupName, item.DataID}] = item
	}
	for _, item := range snap.BetaItems {
		s.betaItems[grayKey{item.NamespaceID, item.GroupName, item.DataID, item.GrayName}] = item
	}
	for _, capacity := range snap.Capacities {
		capacity.Usage, capacity.UsageSize = 0, 0
		s.capacity[key{capacity.NamespaceID, capacity.GroupName, ""}] = capacity
	}
}

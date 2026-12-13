package config

import (
	"context"
	"fmt"
	"sort"
)

// configSnapshot captures all config items, beta items, history, and ID
// counters so a restore reproduces the exact pre-backup state.
type configSnapshot struct {
	Items         []Item        `json:"items"`
	BetaItems     []BetaItem    `json:"betaItems"`
	History       []HistoryItem `json:"history"`
	Capacities    []Capacity    `json:"capacities,omitempty"`
	NextID        int64         `json:"nextId"`
	NextHistoryID int64         `json:"nextHistoryId"`
}

// SnapshotKey identifies the config service in backup envelopes.
func (s *Service) SnapshotKey() string { return "config" }

// Snapshot returns the full config state for backup.
func (s *Service) Snapshot() (any, error) {
	return s.SnapshotContext(context.Background())
}

// SnapshotContext is the context-aware version of Snapshot.
func (s *Service) SnapshotContext(ctx context.Context) (any, error) {
	if err := checkConfigContext(ctx); err != nil {
		return nil, err
	}
	if err := s.RefreshState(ctx); err != nil {
		return nil, err
	}
	return s.snapshotMemory()
}

func (s *Service) snapshotMemory() (any, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	snap := configSnapshot{
		NextID:        s.nextID,
		NextHistoryID: s.nextHistoryID,
	}
	for _, item := range s.items {
		snap.Items = append(snap.Items, item)
	}
	sort.Slice(snap.Items, func(i, j int) bool {
		return itemLess(snap.Items[i], snap.Items[j])
	})
	for _, item := range s.betaItems {
		snap.BetaItems = append(snap.BetaItems, item)
	}
	sort.Slice(snap.BetaItems, func(i, j int) bool {
		a, b := snap.BetaItems[i], snap.BetaItems[j]
		if itemLess(a.Item, b.Item) {
			return true
		}
		if itemLess(b.Item, a.Item) {
			return false
		}
		return a.GrayName < b.GrayName
	})
	snap.History = append(snap.History, s.history...)
	sort.Slice(snap.History, func(i, j int) bool {
		if snap.History[i].ID != snap.History[j].ID {
			return snap.History[i].ID < snap.History[j].ID
		}
		return snap.History[i].ModifyTime < snap.History[j].ModifyTime
	})
	for _, capacity := range s.capacity {
		capacity.Usage, capacity.UsageSize = 0, 0
		snap.Capacities = append(snap.Capacities, capacity)
	}
	sort.Slice(snap.Capacities, func(i, j int) bool {
		if snap.Capacities[i].NamespaceID != snap.Capacities[j].NamespaceID {
			return snap.Capacities[i].NamespaceID < snap.Capacities[j].NamespaceID
		}
		return snap.Capacities[i].GroupName < snap.Capacities[j].GroupName
	})
	return snap, nil
}

// Restore replaces all config state from the decoded snapshot.
func (s *Service) Restore(data any) error {
	return s.RestoreContext(context.Background(), data)
}

// RestoreContext is the context-aware version of Restore.
func (s *Service) RestoreContext(ctx context.Context, data any) error {
	if err := checkConfigContext(ctx); err != nil {
		return err
	}
	snap, err := snapshotFromValue(data)
	if err != nil {
		return err
	}
	if s.stateStore() != nil {
		return s.updateStateContext(ctx, func(candidate *Service) error {
			candidate.applySnapshotLocked(snap)
			return nil
		})
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.applySnapshotLocked(snap)
	return nil
}

func itemLess(a, b Item) bool {
	if a.NamespaceID != b.NamespaceID {
		return a.NamespaceID < b.NamespaceID
	}
	if a.GroupName != b.GroupName {
		return a.GroupName < b.GroupName
	}
	return a.DataID < b.DataID
}

func decodeConfigItems(raw any) ([]Item, error) {
	if raw == nil {
		return nil, nil
	}
	items, ok := raw.([]any)
	if !ok {
		return nil, errConfigSnapshotShape
	}
	out := make([]Item, 0, len(items))
	for _, entry := range items {
		m, ok := entry.(map[string]any)
		if !ok {
			return nil, errConfigSnapshotShape
		}
		out = append(out, decodeItem(m))
	}
	return out, nil
}

func decodeConfigBetaItems(raw any) ([]BetaItem, error) {
	if raw == nil {
		return nil, nil
	}
	items, ok := raw.([]any)
	if !ok {
		return nil, errConfigSnapshotShape
	}
	out := make([]BetaItem, 0, len(items))
	for _, entry := range items {
		m, ok := entry.(map[string]any)
		if !ok {
			return nil, errConfigSnapshotShape
		}
		b := BetaItem{Item: decodeItem(m)}
		if v, ok := m["grayName"].(string); ok {
			b.GrayName = v
		}
		if v, ok := m["grayRule"].(string); ok {
			b.GrayRule = v
		}
		out = append(out, b)
	}
	return out, nil
}

func decodeConfigHistory(raw any) ([]HistoryItem, error) {
	if raw == nil {
		return nil, nil
	}
	items, ok := raw.([]any)
	if !ok {
		return nil, errConfigSnapshotShape
	}
	out := make([]HistoryItem, 0, len(items))
	for _, entry := range items {
		m, ok := entry.(map[string]any)
		if !ok {
			return nil, errConfigSnapshotShape
		}
		out = append(out, decodeHistory(m))
	}
	return out, nil
}

func decodeItem(m map[string]any) Item {
	item := Item{}
	if v, ok := m["id"].(string); ok {
		item.ID = v
	}
	if v, ok := m["namespaceId"].(string); ok {
		item.NamespaceID = v
	}
	if v, ok := m["groupName"].(string); ok {
		item.GroupName = v
	}
	if v, ok := m["dataId"].(string); ok {
		item.DataID = v
	}
	if v, ok := m["content"].(string); ok {
		item.Content = v
	}
	if v, ok := m["md5"].(string); ok {
		item.MD5 = v
	}
	if v, ok := m["type"].(string); ok {
		item.Type = v
	}
	if v, ok := m["desc"].(string); ok {
		item.Desc = v
	}
	if v, ok := m["configTags"].(string); ok {
		item.ConfigTags = v
	}
	if v, ok := m["appName"].(string); ok {
		item.AppName = v
	}
	if v, ok := m["encryptedDataKey"].(string); ok {
		item.EncryptedDataKey = v
	}
	if n, err := decodeInt(m["createTime"]); err == nil {
		item.CreateTime = n
	}
	if n, err := decodeInt(m["modifyTime"]); err == nil {
		item.ModifyTime = n
	}
	if v, ok := m["createUser"].(string); ok {
		item.CreateUser = v
	}
	if v, ok := m["createIp"].(string); ok {
		item.CreateIP = v
	}
	return item
}

func decodeHistory(m map[string]any) HistoryItem {
	h := HistoryItem{}
	if n, err := decodeInt(m["id"]); err == nil {
		h.ID = n
	}
	if v, ok := m["namespaceId"].(string); ok {
		h.NamespaceID = v
	}
	if v, ok := m["groupName"].(string); ok {
		h.GroupName = v
	}
	if v, ok := m["dataId"].(string); ok {
		h.DataID = v
	}
	if v, ok := m["content"].(string); ok {
		h.Content = v
	}
	if v, ok := m["md5"].(string); ok {
		h.MD5 = v
	}
	if v, ok := m["type"].(string); ok {
		h.Type = v
	}
	if v, ok := m["desc"].(string); ok {
		h.Desc = v
	}
	if v, ok := m["configTags"].(string); ok {
		h.ConfigTags = v
	}
	if v, ok := m["appName"].(string); ok {
		h.AppName = v
	}
	if v, ok := m["encryptedDataKey"].(string); ok {
		h.EncryptedDataKey = v
	}
	if n, err := decodeInt(m["createTime"]); err == nil {
		h.CreateTime = n
	}
	if n, err := decodeInt(m["modifyTime"]); err == nil {
		h.ModifyTime = n
	}
	if v, ok := m["srcIp"].(string); ok {
		h.SrcIP = v
	}
	if v, ok := m["srcUser"].(string); ok {
		h.SrcUser = v
	}
	if v, ok := m["opType"].(string); ok {
		h.OpType = v
	}
	if v, ok := m["publishType"].(string); ok {
		h.PublishType = v
	}
	return h
}

func decodeInt(raw any) (int64, error) {
	switch v := raw.(type) {
	case float64:
		return int64(v), nil
	case int:
		return int64(v), nil
	case int64:
		return v, nil
	default:
		return 0, fmt.Errorf("not a number")
	}
}

var errConfigSnapshotShape = snapshotShapeError("config snapshot shape mismatch")

type snapshotShapeError string

func (e snapshotShapeError) Error() string { return string(e) }

package auth

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strings"

	"golang.org/x/crypto/bcrypt"
)

// authSnapshotEntry mirrors a user row including salted hash so backups can
// restore credentials without knowing plaintext passwords.
type authSnapshotEntry struct {
	Username    string   `json:"username"`
	Password    string   `json:"password"`
	Salt        string   `json:"salt"`
	Enabled     bool     `json:"enabled"`
	GlobalAdmin bool     `json:"globalAdmin"`
	Roles       []string `json:"roles"`
}

type authPermissionEntry struct {
	Role     string `json:"role"`
	Resource string `json:"resource"`
	Action   string `json:"action"`
}

type authSnapshot struct {
	Users       []authSnapshotEntry   `json:"users"`
	Permissions []authPermissionEntry `json:"permissions"`
	// Preserve roles with no current members. Older snapshots omit this field.
	RoleNames []string `json:"roleNames,omitempty"`
}

// SnapshotKey identifies the auth service in backup envelopes.
func (s *Service) SnapshotKey() string { return "auth" }

// Snapshot reads current persistent state when bound, then returns users,
// credential hashes, role bindings, and permissions. Tokens are excluded.
func (s *Service) Snapshot() (any, error) {
	return s.SnapshotContext(context.Background())
}

// SnapshotContext reads a current backup with the caller's cancellation.
func (s *Service) SnapshotContext(ctx context.Context) (any, error) {
	if err := s.RefreshState(ctx); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.snapshotLocked(), nil
}

func (s *Service) snapshotLocked() authSnapshot {
	users := make([]authSnapshotEntry, 0, len(s.users))
	for name, u := range s.users {
		roles := make([]string, 0, len(s.userRoles[name]))
		for role := range s.userRoles[name] {
			roles = append(roles, role)
		}
		sort.Strings(roles)
		users = append(users, authSnapshotEntry{
			Username: u.Username, Password: u.Password, Salt: u.Salt,
			Enabled: u.Enabled, GlobalAdmin: u.GlobalAdmin, Roles: roles,
		})
	}
	sort.Slice(users, func(i, j int) bool { return users[i].Username < users[j].Username })
	perms := make([]authPermissionEntry, 0)
	for _, list := range s.permissions {
		for _, permission := range list {
			perms = append(perms, authPermissionEntry(permission))
		}
	}
	sort.Slice(perms, func(i, j int) bool {
		if perms[i].Role != perms[j].Role {
			return perms[i].Role < perms[j].Role
		}
		if perms[i].Resource != perms[j].Resource {
			return perms[i].Resource < perms[j].Resource
		}
		return perms[i].Action < perms[j].Action
	})
	roleNames := make([]string, 0, len(s.roles))
	for role := range s.roles {
		roleNames = append(roleNames, role)
	}
	sort.Strings(roleNames)
	return authSnapshot{Users: users, Permissions: perms, RoleNames: roleNames}
}

// ValidateSnapshot checks the complete auth shape without changing memory or
// persistence. Coordinators can call it before restoring any service.
func (s *Service) ValidateSnapshot(data any) error {
	_, err := decodeAuthSnapshot(data)
	return err
}

// Restore is an explicit replacement of identities, credentials, and grants.
// When bound, it commits a new revision before installing it locally. Restoring
// earlier credentials can make still-unexpired tokens for those credentials
// valid again; callers must treat this as an identity-recovery operation.
func (s *Service) Restore(data any) error {
	return s.RestoreContext(context.Background(), data)
}

// RestoreContext validates and persists an explicit identity replacement.
func (s *Service) RestoreContext(ctx context.Context, data any) error {
	current, err := decodeAuthSnapshot(data)
	if err != nil {
		return err
	}
	return s.updateState(ctx, func(candidate *Service) error {
		candidate.installAuthLocked(current)
		return nil
	})
}

// decodeAuthSnapshot creates detached state. It is also used for backend loads,
// which must never call Restore and accidentally write their input back.
func decodeAuthSnapshot(data any) (*Service, error) {
	if typed, ok := data.(authSnapshot); ok {
		raw, err := json.Marshal(typed)
		if err != nil || json.Unmarshal(raw, &data) != nil {
			return nil, errAuthSnapshotShape
		}
	}
	snap, ok := data.(map[string]any)
	if !ok {
		return nil, errAuthSnapshotShape
	}
	users, err := decodeAuthUsers(snap["users"])
	if err != nil {
		return nil, err
	}
	permissions, err := decodeAuthPermissions(snap["permissions"])
	if err != nil {
		return nil, err
	}
	current := &Service{
		users: make(map[string]*User), roles: make(map[string][]string),
		userRoles: make(map[string]map[string]bool), permissions: make(map[string][]Permission),
	}
	if raw, exists := snap["roleNames"]; exists {
		items, ok := raw.([]any)
		if !ok {
			return nil, errAuthSnapshotShape
		}
		for _, item := range items {
			role, ok := item.(string)
			if !ok || strings.TrimSpace(role) == "" {
				return nil, errAuthSnapshotShape
			}
			if _, exists := current.roles[role]; exists {
				return nil, errAuthSnapshotShape
			}
			current.roles[role] = []string{}
		}
	}
	for _, entry := range users {
		if _, exists := current.users[entry.Username]; exists {
			return nil, errAuthSnapshotShape
		}
		current.users[entry.Username] = &User{
			Username: entry.Username, Password: entry.Password, Salt: entry.Salt,
			Enabled: entry.Enabled, GlobalAdmin: entry.GlobalAdmin,
		}
		roles := make(map[string]bool, len(entry.Roles))
		for _, role := range entry.Roles {
			if roles[role] {
				return nil, errAuthSnapshotShape
			}
			roles[role] = true
			current.roles[role] = append(current.roles[role], entry.Username)
		}
		current.userRoles[entry.Username] = roles
	}
	seen := make(map[Permission]bool, len(permissions))
	for _, entry := range permissions {
		permission := Permission(entry)
		if seen[permission] {
			return nil, errAuthSnapshotShape
		}
		seen[permission] = true
		current.permissions[entry.Role] = append(current.permissions[entry.Role], permission)
	}
	return current, nil
}

func decodeAuthUsers(raw any) ([]authSnapshotEntry, error) {
	items, ok := raw.([]any)
	if !ok {
		return nil, errAuthSnapshotShape
	}
	out := make([]authSnapshotEntry, 0, len(items))
	for _, item := range items {
		entry, ok := item.(map[string]any)
		if !ok {
			return nil, errAuthSnapshotShape
		}
		var user authSnapshotEntry
		if user.Username, ok = entry["username"].(string); !ok || strings.TrimSpace(user.Username) == "" || len(strings.TrimSpace(user.Username)) > 64 {
			return nil, errAuthSnapshotShape
		}
		if user.Password, ok = entry["password"].(string); !ok {
			return nil, errAuthSnapshotShape
		}
		if user.Salt, ok = entry["salt"].(string); !ok {
			return nil, errAuthSnapshotShape
		}
		if user.Enabled, ok = entry["enabled"].(bool); !ok {
			return nil, errAuthSnapshotShape
		}
		if user.GlobalAdmin, ok = entry["globalAdmin"].(bool); !ok {
			return nil, errAuthSnapshotShape
		}
		if isLegacyHash(user.Password) {
			hash, err := hex.DecodeString(user.Password)
			if err != nil || len(hash) != 32 {
				return nil, errAuthSnapshotShape
			}
		} else if _, err := bcrypt.Cost([]byte(strings.TrimPrefix(user.Password, hashPrefixBcrypt))); err != nil {
			return nil, errAuthSnapshotShape
		}
		if rawRoles := entry["roles"]; rawRoles != nil {
			roles, ok := rawRoles.([]any)
			if !ok {
				return nil, errAuthSnapshotShape
			}
			for _, item := range roles {
				role, ok := item.(string)
				if !ok || strings.TrimSpace(role) == "" {
					return nil, errAuthSnapshotShape
				}
				user.Roles = append(user.Roles, role)
			}
		}
		out = append(out, user)
	}
	return out, nil
}

func decodeAuthPermissions(raw any) ([]authPermissionEntry, error) {
	items, ok := raw.([]any)
	if !ok {
		return nil, errAuthSnapshotShape
	}
	out := make([]authPermissionEntry, 0, len(items))
	for _, item := range items {
		entry, ok := item.(map[string]any)
		if !ok {
			return nil, errAuthSnapshotShape
		}
		var permission authPermissionEntry
		if permission.Role, ok = entry["role"].(string); !ok {
			return nil, errAuthSnapshotShape
		}
		if permission.Resource, ok = entry["resource"].(string); !ok {
			return nil, errAuthSnapshotShape
		}
		if permission.Action, ok = entry["action"].(string); !ok || validatePermission(permission.Role, permission.Resource, permission.Action) != nil {
			return nil, errAuthSnapshotShape
		}
		out = append(out, permission)
	}
	return out, nil
}

var errAuthSnapshotShape = snapshotShapeError("auth snapshot shape mismatch")

type snapshotShapeError string

func (e snapshotShapeError) Error() string { return string(e) }

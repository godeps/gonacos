package auth

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"
)

const (
	// DefaultAdminUser is the Nacos default admin username.
	DefaultAdminUser = "nacos"
	// DefaultAdminPassword is the Nacos default admin password.
	DefaultAdminPassword = "nacos"
	// AdminRole is the Nacos global admin role name.
	AdminRole = "ROLE_ADMIN"
	// DefaultTokenTTL is the default token lifetime in seconds.
	DefaultTokenTTL = 18000 // 5 hours, matches Nacos default
	// TokenPrefix is the Authorization header value prefix.
	TokenPrefix = "Bearer "
	// AuthorizationHeader is the header that carries the access token.
	AuthorizationHeader = "Authorization"
)

var (
	ErrMissingUsername       = errors.New("username is required")
	ErrMissingPassword       = errors.New("password is required")
	ErrMissingRole           = errors.New("role is required")
	ErrMissingResource       = errors.New("resource is required")
	ErrMissingAction         = errors.New("action is required")
	ErrUserExists            = errors.New("user already exists")
	ErrUserNotFound          = errors.New("user not found")
	ErrRoleExists            = errors.New("role already exists")
	ErrRoleNotFound          = errors.New("role not found")
	ErrPermissionExists      = errors.New("permission already exists")
	ErrPermissionNotFound    = errors.New("permission not found")
	ErrInvalidCredentials    = errors.New("invalid username or password")
	ErrInvalidToken          = errors.New("invalid token")
	ErrExpiredToken          = errors.New("token expired")
	ErrAdminExists           = errors.New("admin user already exists")
	ErrAccessDenied          = errors.New("access denied")
	ErrInvalidUsernameFormat = errors.New("invalid username format")
	ErrInvalidPasswordFormat = errors.New("invalid password format")
)

// User is the Nacos-compatible user representation.
type User struct {
	Username    string `json:"username"`
	Password    string `json:"-"`
	Salt        string `json:"-"`
	Enabled     bool   `json:"enabled"`
	GlobalAdmin bool   `json:"globalAdmin"`
}

// Role is the Nacos-compatible role representation.
type Role struct {
	Role     string `json:"role"`
	Username string `json:"username"`
}

// Permission is the Nacos-compatible permission representation.
type Permission struct {
	Role     string `json:"role"`
	Resource string `json:"resource"`
	Action   string `json:"action"`
}

// UserPage is the Nacos-compatible paginated user list.
type UserPage struct {
	TotalCount     int    `json:"totalCount"`
	PageNumber     int    `json:"pageNumber"`
	PagesAvailable int    `json:"pagesAvailable"`
	PageItems      []User `json:"pageItems"`
}

// RolePage is the Nacos-compatible paginated role list.
type RolePage struct {
	TotalCount     int    `json:"totalCount"`
	PageNumber     int    `json:"pageNumber"`
	PagesAvailable int    `json:"pagesAvailable"`
	PageItems      []Role `json:"pageItems"`
}

// PermissionPage is the Nacos-compatible paginated permission list.
type PermissionPage struct {
	TotalCount     int          `json:"totalCount"`
	PageNumber     int          `json:"pageNumber"`
	PagesAvailable int          `json:"pagesAvailable"`
	PageItems      []Permission `json:"pageItems"`
}

// Service owns the in-memory auth registry and token signer.
type Service struct {
	// stateMu serializes this instance's backend reads, writes and installs.
	// It is never held during password hashing or verification.
	stateMu     stateMutex
	state       *stateBinding
	mu          sync.RWMutex
	users       map[string]*User
	roles       map[string][]string        // role -> []username
	userRoles   map[string]map[string]bool // username -> set(role)
	permissions map[string][]Permission    // role -> []permission
	tokens      *tokenManager
}

// NewService creates an auth Service with a random signing secret. The default
// admin user is not seeded here; call BootstrapAdmin explicitly. Panics if the
// system CSPRNG is unavailable, which is a fatal initialization error.
func NewService() *Service {
	secret, err := randomSecret()
	if err != nil {
		panic("auth: cannot read system CSPRNG: " + err.Error())
	}
	return NewServiceWithSecret(secret)
}

// NewServiceWithSecret creates an auth Service signed with the provided secret.
// Use this when running multiple nodes that must verify each other's tokens —
// all nodes in a cluster must share the same secret. An empty secret produces
// a Service whose tokens are unsigned and rejected on verify, which is useful
// only for tests that disable auth.
func NewServiceWithSecret(secret string) *Service {
	return &Service{
		users:       map[string]*User{},
		roles:       map[string][]string{},
		userRoles:   map[string]map[string]bool{},
		permissions: map[string][]Permission{},
		tokens:      newTokenManager(secret),
	}
}

// BootstrapAdmin seeds the default admin user if no admin exists yet. Returns
// ErrAdminExists if an admin user already exists.
func (s *Service) BootstrapAdmin(password string) (User, error) {
	return s.BootstrapAdminContext(context.Background(), password)
}

// BootstrapAdminContext is BootstrapAdmin with cancellation for persistent state operations.
func (s *Service) BootstrapAdminContext(ctx context.Context, password string) (User, error) {
	if err := checkAuthContext(ctx); err != nil {
		return User{}, err
	}
	if password == "" {
		password = DefaultAdminPassword
	}
	user, err := newUserWithPassword(DefaultAdminUser, password, true)
	if err != nil {
		return User{}, err
	}
	err = s.updateState(ctx, func(current *Service) error {
		if current.hasAdminLocked() {
			return ErrAdminExists
		}
		if _, ok := current.users[DefaultAdminUser]; ok {
			return ErrAdminExists
		}
		created := *user
		current.users[DefaultAdminUser] = &created
		current.roles[AdminRole] = append(current.roles[AdminRole], DefaultAdminUser)
		current.userRoles[DefaultAdminUser] = map[string]bool{AdminRole: true}
		return nil
	})
	if err != nil {
		return User{}, err
	}
	return *user, nil
}

// CreateUser registers a new non-admin user. Returns ErrUserExists if the
// username is taken.
func (s *Service) CreateUser(username, password string) (User, error) {
	return s.CreateUserContext(context.Background(), username, password)
}

// CreateUserContext is CreateUser with cancellation for persistent state operations.
func (s *Service) CreateUserContext(ctx context.Context, username, password string) (User, error) {
	if err := checkAuthContext(ctx); err != nil {
		return User{}, err
	}
	if err := validateCredentials(username, password); err != nil {
		return User{}, err
	}
	// Compute one hash, outside the transaction. A CAS retry must reuse it.
	user, err := newUserWithPassword(username, password, false)
	if err != nil {
		return User{}, err
	}
	err = s.updateState(ctx, func(current *Service) error {
		if _, ok := current.users[username]; ok {
			return ErrUserExists
		}
		created := *user
		current.users[username] = &created
		current.userRoles[username] = map[string]bool{}
		return nil
	})
	if err != nil {
		return User{}, err
	}
	return *user, nil
}

// DeleteUser removes a user and revokes all role bindings and tokens.
func (s *Service) DeleteUser(username string) error {
	return s.DeleteUserContext(context.Background(), username)
}

// DeleteUserContext is DeleteUser with cancellation for persistent state operations.
func (s *Service) DeleteUserContext(ctx context.Context, username string) error {
	if username = strings.TrimSpace(username); username == "" {
		return ErrMissingUsername
	}
	err := s.updateState(ctx, func(current *Service) error {
		if _, ok := current.users[username]; !ok {
			return ErrUserNotFound
		}
		delete(current.users, username)
		for role, members := range current.roles {
			filtered := members[:0]
			for _, name := range members {
				if name != username {
					filtered = append(filtered, name)
				}
			}
			current.roles[role] = filtered
		}
		delete(current.userRoles, username)
		return nil
	})
	if err == nil {
		s.tokens.revokeUser(username)
	}
	return err
}

// UpdateUser changes the user's password. Tokens issued for the user are
// revoked so the user must re-authenticate.
func (s *Service) UpdateUser(username, newPassword string) error {
	return s.UpdateUserContext(context.Background(), username, newPassword)
}

// UpdateUserContext is UpdateUser with cancellation for persistent state operations.
func (s *Service) UpdateUserContext(ctx context.Context, username, newPassword string) error {
	if err := checkAuthContext(ctx); err != nil {
		return err
	}
	if err := validateCredentials(username, newPassword); err != nil {
		return err
	}
	salt, hash, err := hashPassword(newPassword)
	if err != nil {
		return err
	}
	err = s.updateState(ctx, func(current *Service) error {
		user, ok := current.users[username]
		if !ok {
			return ErrUserNotFound
		}
		user.Salt = salt
		user.Password = hash
		return nil
	})
	if err == nil {
		s.tokens.revokeUser(username)
	}
	return err
}

// ListUsers returns a paginated user list. The search flag toggles blur vs
// exact matching against the username substring.
func (s *Service) ListUsers(pageNo, pageSize int, username, search string) (UserPage, error) {
	return s.ListUsersContext(context.Background(), pageNo, pageSize, username, search)
}

// ListUsersContext is ListUsers with cancellation for persistent state operations.
func (s *Service) ListUsersContext(ctx context.Context, pageNo, pageSize int, username, search string) (UserPage, error) {
	if err := s.RefreshState(ctx); err != nil {
		return UserPage{}, err
	}
	if pageNo <= 0 {
		pageNo = 1
	}
	if pageSize <= 0 {
		pageSize = 100
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	var matches []*User
	for _, u := range s.users {
		if username == "" {
			matches = append(matches, u)
			continue
		}
		if strings.EqualFold(search, "blur") {
			if strings.Contains(strings.ToLower(u.Username), strings.ToLower(username)) {
				matches = append(matches, u)
			}
		} else if u.Username == username {
			matches = append(matches, u)
		}
	}
	sort.Slice(matches, func(i, j int) bool { return matches[i].Username < matches[j].Username })

	total := len(matches)
	pages := (total + pageSize - 1) / pageSize
	start := (pageNo - 1) * pageSize
	if start > total {
		start = total
	}
	end := start + pageSize
	if end > total {
		end = total
	}
	items := make([]User, 0, end-start)
	for _, u := range matches[start:end] {
		items = append(items, *u)
	}
	return UserPage{
		TotalCount:     total,
		PageNumber:     pageNo,
		PagesAvailable: pages,
		PageItems:      items,
	}, nil
}

// SearchUsers returns usernames matching the substring.
func (s *Service) SearchUsers(prefix string) ([]string, error) {
	return s.SearchUsersContext(context.Background(), prefix)
}

// SearchUsersContext is SearchUsers with cancellation for persistent state operations.
func (s *Service) SearchUsersContext(ctx context.Context, prefix string) ([]string, error) {
	if err := s.RefreshState(ctx); err != nil {
		return nil, err
	}
	prefix = strings.ToLower(strings.TrimSpace(prefix))
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []string
	for name := range s.users {
		if prefix == "" || strings.Contains(strings.ToLower(name), prefix) {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out, nil
}

// CreateRole binds a role to a user. The role is created if it does not exist.
func (s *Service) CreateRole(role, username string) error {
	return s.CreateRoleContext(context.Background(), role, username)
}

// CreateRoleContext is CreateRole with cancellation for persistent state operations.
func (s *Service) CreateRoleContext(ctx context.Context, role, username string) error {
	if role = strings.TrimSpace(role); role == "" {
		return ErrMissingRole
	}
	if username = strings.TrimSpace(username); username == "" {
		return ErrMissingUsername
	}
	return s.updateState(ctx, func(current *Service) error {
		if _, ok := current.users[username]; !ok {
			return ErrUserNotFound
		}
		if current.userRoles[username] == nil {
			current.userRoles[username] = map[string]bool{}
		}
		if current.userRoles[username][role] {
			return ErrRoleExists
		}
		current.userRoles[username][role] = true
		current.roles[role] = append(current.roles[role], username)
		return nil
	})
}

// DeleteRole removes a role binding. If username is empty the entire role is
// removed.
func (s *Service) DeleteRole(role, username string) error {
	return s.DeleteRoleContext(context.Background(), role, username)
}

// DeleteRoleContext is DeleteRole with cancellation for persistent state operations.
func (s *Service) DeleteRoleContext(ctx context.Context, role, username string) error {
	if role = strings.TrimSpace(role); role == "" {
		return ErrMissingRole
	}
	return s.updateState(ctx, func(current *Service) error {
		members, ok := current.roles[role]
		if !ok {
			return ErrRoleNotFound
		}
		if username == "" {
			delete(current.roles, role)
			for _, name := range members {
				delete(current.userRoles[name], role)
			}
			return nil
		}
		if _, ok := current.userRoles[username]; !ok || !current.userRoles[username][role] {
			return ErrRoleNotFound
		}
		delete(current.userRoles[username], role)
		filtered := members[:0]
		for _, name := range members {
			if name != username {
				filtered = append(filtered, name)
			}
		}
		if len(filtered) == 0 {
			delete(current.roles, role)
		} else {
			current.roles[role] = filtered
		}
		return nil
	})
}

// ListRoles returns a paginated role list filtered by username and/or role.
func (s *Service) ListRoles(pageNo, pageSize int, username, role, search string) (RolePage, error) {
	return s.ListRolesContext(context.Background(), pageNo, pageSize, username, role, search)
}

// ListRolesContext is ListRoles with cancellation for persistent state operations.
func (s *Service) ListRolesContext(ctx context.Context, pageNo, pageSize int, username, role, search string) (RolePage, error) {
	if err := s.RefreshState(ctx); err != nil {
		return RolePage{}, err
	}
	if pageNo <= 0 {
		pageNo = 1
	}
	if pageSize <= 0 {
		pageSize = 100
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	var matches []Role
	for roleName, members := range s.roles {
		if role != "" {
			if strings.EqualFold(search, "blur") {
				if !strings.Contains(strings.ToLower(roleName), strings.ToLower(role)) {
					continue
				}
			} else if roleName != role {
				continue
			}
		}
		for _, name := range members {
			if username != "" && name != username {
				continue
			}
			matches = append(matches, Role{Role: roleName, Username: name})
		}
	}
	sort.Slice(matches, func(i, j int) bool {
		if matches[i].Role != matches[j].Role {
			return matches[i].Role < matches[j].Role
		}
		return matches[i].Username < matches[j].Username
	})

	total := len(matches)
	pages := (total + pageSize - 1) / pageSize
	start := (pageNo - 1) * pageSize
	if start > total {
		start = total
	}
	end := start + pageSize
	if end > total {
		end = total
	}
	return RolePage{
		TotalCount:     total,
		PageNumber:     pageNo,
		PagesAvailable: pages,
		PageItems:      matches[start:end],
	}, nil
}

// SearchRoles returns role names matching the substring.
func (s *Service) SearchRoles(prefix string) ([]string, error) {
	return s.SearchRolesContext(context.Background(), prefix)
}

// SearchRolesContext is SearchRoles with cancellation for persistent state operations.
func (s *Service) SearchRolesContext(ctx context.Context, prefix string) ([]string, error) {
	if err := s.RefreshState(ctx); err != nil {
		return nil, err
	}
	prefix = strings.ToLower(strings.TrimSpace(prefix))
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []string
	for role := range s.roles {
		if prefix == "" || strings.Contains(strings.ToLower(role), prefix) {
			out = append(out, role)
		}
	}
	sort.Strings(out)
	return out, nil
}

// CreatePermission binds a permission to a role.
func (s *Service) CreatePermission(role, resource, action string) error {
	return s.CreatePermissionContext(context.Background(), role, resource, action)
}

// CreatePermissionContext is CreatePermission with cancellation for persistent state operations.
func (s *Service) CreatePermissionContext(ctx context.Context, role, resource, action string) error {
	if err := validatePermission(role, resource, action); err != nil {
		return err
	}
	return s.updateState(ctx, func(current *Service) error {
		if _, ok := current.roles[role]; !ok {
			return ErrRoleNotFound
		}
		for _, p := range current.permissions[role] {
			if p.Resource == resource && p.Action == action {
				return ErrPermissionExists
			}
		}
		current.permissions[role] = append(current.permissions[role], Permission{Role: role, Resource: resource, Action: action})
		return nil
	})
}

// DeletePermission removes a permission from a role.
func (s *Service) DeletePermission(role, resource, action string) error {
	return s.DeletePermissionContext(context.Background(), role, resource, action)
}

// DeletePermissionContext is DeletePermission with cancellation for persistent state operations.
func (s *Service) DeletePermissionContext(ctx context.Context, role, resource, action string) error {
	if err := validatePermission(role, resource, action); err != nil {
		return err
	}
	return s.updateState(ctx, func(current *Service) error {
		perms := current.permissions[role]
		for i, p := range perms {
			if p.Resource == resource && p.Action == action {
				current.permissions[role] = append(perms[:i], perms[i+1:]...)
				return nil
			}
		}
		return ErrPermissionNotFound
	})
}

// ListPermissions returns a paginated permission list filtered by role.
func (s *Service) ListPermissions(pageNo, pageSize int, role, search string) (PermissionPage, error) {
	return s.ListPermissionsContext(context.Background(), pageNo, pageSize, role, search)
}

// ListPermissionsContext is ListPermissions with cancellation for persistent state operations.
func (s *Service) ListPermissionsContext(ctx context.Context, pageNo, pageSize int, role, search string) (PermissionPage, error) {
	if err := s.RefreshState(ctx); err != nil {
		return PermissionPage{}, err
	}
	if pageNo <= 0 {
		pageNo = 1
	}
	if pageSize <= 0 {
		pageSize = 100
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	var matches []Permission
	for roleName, perms := range s.permissions {
		if role != "" {
			if strings.EqualFold(search, "blur") {
				if !strings.Contains(strings.ToLower(roleName), strings.ToLower(role)) {
					continue
				}
			} else if roleName != role {
				continue
			}
		}
		matches = append(matches, perms...)
	}
	sort.Slice(matches, func(i, j int) bool {
		if matches[i].Role != matches[j].Role {
			return matches[i].Role < matches[j].Role
		}
		if matches[i].Resource != matches[j].Resource {
			return matches[i].Resource < matches[j].Resource
		}
		return matches[i].Action < matches[j].Action
	})

	total := len(matches)
	pages := (total + pageSize - 1) / pageSize
	start := (pageNo - 1) * pageSize
	if start > total {
		start = total
	}
	end := start + pageSize
	if end > total {
		end = total
	}
	return PermissionPage{
		TotalCount:     total,
		PageNumber:     pageNo,
		PagesAvailable: pages,
		PageItems:      matches[start:end],
	}, nil
}

// HasPermission reports whether a permission is already bound to a role.
func (s *Service) HasPermission(role, resource, action string) (bool, error) {
	return s.HasPermissionContext(context.Background(), role, resource, action)
}

// HasPermissionContext is HasPermission with cancellation for persistent state operations.
func (s *Service) HasPermissionContext(ctx context.Context, role, resource, action string) (bool, error) {
	if err := s.RefreshState(ctx); err != nil {
		return false, err
	}
	if err := validatePermission(role, resource, action); err != nil {
		return false, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, p := range s.permissions[role] {
		if p.Resource == resource && p.Action == action {
			return true, nil
		}
	}
	return false, nil
}

// Login authenticates a user and returns an access token with metadata.
func (s *Service) Login(username, password string) (LoginResult, error) {
	return s.LoginContext(context.Background(), username, password)
}

// LoginContext verifies a current credential and persists any legacy-hash
// migration before issuing a token. Password work does not hold the state lock.
func (s *Service) LoginContext(ctx context.Context, username, password string) (LoginResult, error) {
	if err := validateCredentials(username, password); err != nil {
		return LoginResult{}, err
	}
	var migratedSalt, migratedHash string
	var migrationPrepared bool
	for attempt := 0; attempt < 3; attempt++ {
		if err := s.RefreshState(ctx); err != nil {
			return LoginResult{}, err
		}
		s.mu.RLock()
		user, ok := s.users[username]
		var verified User
		if ok {
			verified = *user
		}
		s.mu.RUnlock()
		if !ok || !verified.Enabled || !verifyPassword(password, verified.Salt, verified.Password) {
			return LoginResult{}, ErrInvalidCredentials
		}
		verifiedVersion := userCredentialVersion(&verified)
		expectedVersion := verifiedVersion
		if isLegacyHash(verified.Password) {
			if !migrationPrepared {
				// A legacy password may exceed bcrypt's supported length.
				// Preserve the existing non-migrating login in that case.
				migratedSalt, migratedHash, _ = hashPassword(password)
				migrationPrepared = true
			}
			if migratedHash != "" {
				err := s.updateState(ctx, func(current *Service) error {
					user, ok := current.users[username]
					if !ok || !user.Enabled || !sameCredentialVersion(user, verifiedVersion) {
						return errCredentialChanged
					}
					user.Salt, user.Password = migratedSalt, migratedHash
					return nil
				})
				if errors.Is(err, errCredentialChanged) {
					continue // Recheck the supplied password against the new credential.
				}
				if err != nil {
					return LoginResult{}, err
				}
				expectedVersion = userCredentialVersion(&User{Salt: migratedSalt, Password: migratedHash})
			}
		}
		// A password or role may have changed while bcrypt was running, or
		// after a successful migration. Never issue from the earlier copy.
		if err := s.RefreshState(ctx); err != nil {
			return LoginResult{}, err
		}
		s.mu.RLock()
		user, ok = s.users[username]
		if !ok || !user.Enabled || !sameCredentialVersion(user, expectedVersion) {
			s.mu.RUnlock()
			continue
		}
		roles := s.userRoles[username]
		globalAdmin := user.GlobalAdmin || roles[AdminRole]
		token, err := s.tokens.issue(username, globalAdmin, roles, DefaultTokenTTL, expectedVersion)
		s.mu.RUnlock()
		if err != nil {
			return LoginResult{}, err
		}
		return LoginResult{AccessToken: token, TokenTTL: DefaultTokenTTL, GlobalAdmin: globalAdmin, Username: username}, nil
	}
	return LoginResult{}, ErrInvalidCredentials
}

// LoginResult is the Nacos-compatible login response.
type LoginResult struct {
	AccessToken string `json:"accessToken"`
	TokenTTL    int    `json:"tokenTtl"`
	GlobalAdmin bool   `json:"globalAdmin"`
	Username    string `json:"username"`
}

// VerifyToken validates a token string and returns the claims.
func (s *Service) VerifyToken(token string) (Claims, error) {
	return s.VerifyTokenContext(context.Background(), token)
}

// VerifyTokenContext also checks the latest stored identity. A backend error
// rejects the request even when a previous local copy would accept the token.
func (s *Service) VerifyTokenContext(ctx context.Context, token string) (Claims, error) {
	claims, err := s.tokens.verify(token)
	if err != nil {
		return Claims{}, err
	}
	if err := s.RefreshState(ctx); err != nil {
		return Claims{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	user, ok := s.users[claims.Username]
	if !ok || !user.Enabled {
		return Claims{}, ErrInvalidToken
	}
	if !sameCredentialVersion(user, claims.CredentialVersion) {
		return Claims{}, ErrExpiredToken
	}
	claims.Roles = make(map[string]bool, len(s.userRoles[claims.Username]))
	for role, bound := range s.userRoles[claims.Username] {
		claims.Roles[role] = bound
	}
	claims.GlobalAdmin = user.GlobalAdmin || claims.Roles[AdminRole]
	return claims, nil
}

func userCredentialVersion(user *User) string {
	return sha256Hex(user.Salt + "\x00" + user.Password)
}

func sameCredentialVersion(user *User, version string) bool {
	return subtle.ConstantTimeCompare([]byte(version), []byte(userCredentialVersion(user))) == 1
}

var errCredentialChanged = errors.New("credential changed during login")

// Authorize checks whether the given claims may perform action on resource.
// Admin users bypass the check. Resource format:
//   - "{namespaceId}:{group}:{signType}/{resourceName}" for config/naming
//   - "console/users", "console/roles", "console/permissions" for console auth
func (s *Service) Authorize(claims Claims, resource, action string) error {
	return s.AuthorizeContext(context.Background(), claims, resource, action)
}

// AuthorizeContext rechecks both the credential and permission. A password
// change between VerifyToken and Authorize therefore invalidates old claims.
func (s *Service) AuthorizeContext(ctx context.Context, claims Claims, resource, action string) error {
	if err := s.RefreshState(ctx); err != nil {
		return err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	user, ok := s.users[claims.Username]
	if !ok || !user.Enabled {
		return ErrAccessDenied
	}
	if !sameCredentialVersion(user, claims.CredentialVersion) {
		return ErrExpiredToken
	}
	roles := s.userRoles[claims.Username]
	if user.GlobalAdmin || roles[AdminRole] {
		return nil
	}
	if resource == "" {
		return nil
	}
	for role, bound := range roles {
		if !bound {
			continue
		}
		for _, p := range s.permissions[role] {
			if !resourceMatches(p.Resource, resource) {
				continue
			}
			if p.Action == action || p.Action == "rw" || p.Action == "" {
				return nil
			}
		}
	}
	return ErrAccessDenied
}

// HasAdmin reports whether an administrator has already been initialized.
// It is used after snapshot restore to avoid replacing an existing password.
func (s *Service) HasAdmin() bool {
	ok, _ := s.HasAdminChecked(context.Background())
	return ok
}

// HasAdminChecked distinguishes missing administrators from unavailable state.
func (s *Service) HasAdminChecked(ctx context.Context) (bool, error) {
	if err := s.RefreshState(ctx); err != nil {
		return false, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.hasAdminLocked(), nil
}

func (s *Service) hasAdminLocked() bool {
	for username, user := range s.users {
		if user.GlobalAdmin || s.userRoles[username][AdminRole] {
			return true
		}
	}
	return false
}

// HasGlobalAdmin returns whether the user holds the ROLE_ADMIN binding.
func (s *Service) HasGlobalAdmin(username string) bool {
	ok, _ := s.HasGlobalAdminChecked(context.Background(), username)
	return ok
}

// HasGlobalAdminChecked reads the latest role binding and reports store errors.
func (s *Service) HasGlobalAdminChecked(ctx context.Context, username string) (bool, error) {
	if err := s.RefreshState(ctx); err != nil {
		return false, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.userRoles[username][AdminRole], nil
}

// GetRoles returns all roles bound to a user.
func (s *Service) GetRoles(username string) []string {
	roles, _ := s.GetRolesChecked(context.Background(), username)
	return roles
}

// GetRolesChecked reads the latest memberships and reports store errors.
func (s *Service) GetRolesChecked(ctx context.Context, username string) ([]string, error) {
	if err := s.RefreshState(ctx); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	roles := s.userRoles[username]
	out := make([]string, 0, len(roles))
	for role := range roles {
		out = append(out, role)
	}
	sort.Strings(out)
	return out, nil
}

func validateCredentials(username, password string) error {
	username = strings.TrimSpace(username)
	if username == "" {
		return ErrMissingUsername
	}
	if len(username) > 64 {
		return ErrInvalidUsernameFormat
	}
	if password == "" {
		return ErrMissingPassword
	}
	if len(password) < 4 || len(password) > 128 {
		return ErrInvalidPasswordFormat
	}
	return nil
}

func validatePermission(role, resource, action string) error {
	if role = strings.TrimSpace(role); role == "" {
		return ErrMissingRole
	}
	if resource = strings.TrimSpace(resource); resource == "" {
		return ErrMissingResource
	}
	if action = strings.TrimSpace(action); action == "" {
		return ErrMissingAction
	}
	switch action {
	case "r", "w", "rw", "read", "write":
	default:
		return fmt.Errorf("invalid action %q", action)
	}
	return nil
}

func newUserWithPassword(username, password string, globalAdmin bool) (*User, error) {
	salt, hash, err := hashPassword(password)
	if err != nil {
		return nil, err
	}
	return &User{
		Username:    username,
		Password:    hash,
		Salt:        salt,
		Enabled:     true,
		GlobalAdmin: globalAdmin,
	}, nil
}

// Password hash format:
//   - New passwords: "bcrypt$<bcrypt-hash>" — bcrypt includes its own salt
//     and a per-hash cost factor, so the Salt field on User is unused for
//     bcrypt hashes (kept for snapshot backward compatibility).
//   - Legacy snapshots: 64-char hex SHA-256 hash with a separate 32-char
//     hex salt. Single-iteration SHA-256 is fast enough that a leaked
//     snapshot is brute-forceable on commodity GPUs; this format is kept
//     only so existing snapshots verify, and is migrated to bcrypt on
//     the next successful login (see [Service.Login]).
const (
	// hashPrefixBcrypt identifies bcrypt-hashed passwords. Legacy SHA-256
	// hashes have no prefix.
	hashPrefixBcrypt = "bcrypt$"
)

// bcryptCost is the work factor for new bcrypt hashes. The default (12) is
// lazily overridable via the GONACOS_BCRYPT_COST env var so tests can
// lower it to bcrypt.MinCost (4) for fast iteration without changing
// production security. 12 strikes a balance: ~250ms verify on modern
// hardware, slow enough to make offline brute-force painful, fast enough
// that interactive login does not feel laggy.
var (
	bcryptCostOnce sync.Once
	bcryptCostVal  int
)

func bcryptCost() int {
	bcryptCostOnce.Do(func() {
		bcryptCostVal = 12
		if v := os.Getenv("GONACOS_BCRYPT_COST"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n >= bcrypt.MinCost && n <= bcrypt.MaxCost {
				bcryptCostVal = n
			}
		}
	})
	return bcryptCostVal
}

// hashPassword generates a bcrypt hash of the password. Returns salt=""
// (bcrypt includes its own salt) and hash="bcrypt$<bcrypt-hash>".
func hashPassword(password string) (string, string, error) {
	h, err := bcrypt.GenerateFromPassword([]byte(password), bcryptCost())
	if err != nil {
		return "", "", err
	}
	return "", hashPrefixBcrypt + string(h), nil
}

// verifyPassword returns true if password matches the stored hash. Dispatches
// on the hash format: bcrypt$-prefixed uses bcrypt; plain hex uses the
// legacy SHA-256 scheme for backward compatibility with existing snapshots.
// Both paths use constant-time comparison.
func verifyPassword(password, salt, hash string) bool {
	if strings.HasPrefix(hash, hashPrefixBcrypt) {
		bhash := strings.TrimPrefix(hash, hashPrefixBcrypt)
		return bcrypt.CompareHashAndPassword([]byte(bhash), []byte(password)) == nil
	}
	candidate := sha256Hex(salt + password)
	return subtle.ConstantTimeCompare([]byte(candidate), []byte(hash)) == 1
}

// isLegacyHash returns true if the stored hash is in the pre-bcrypt SHA-256
// format (no algorithm prefix). Login uses this to decide whether to
// transparently re-hash the password with bcrypt after a successful verify.
func isLegacyHash(hash string) bool {
	return !strings.HasPrefix(hash, hashPrefixBcrypt)
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func randomSecret() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

// tokenManager issues and verifies HMAC-SHA256 JWT-like tokens.
type tokenManager struct {
	mu     sync.Mutex
	secret []byte
	// revokedByUser tracks per-user revocation generations. A token issued
	// with a Gen strictly less than the recorded generation is rejected on
	// verify. The generation is a monotonically increasing counter to avoid
	// sub-second timestamp collisions.
	revokedByUser map[string]int64
	// nextGen is the next revocation generation to hand out.
	nextGen int64
}

func newTokenManager(secret string) *tokenManager {
	return &tokenManager{secret: []byte(secret), revokedByUser: map[string]int64{}}
}

// Claims is the verified token payload.
type Claims struct {
	Username          string          `json:"username"`
	GlobalAdmin       bool            `json:"admin"`
	Roles             map[string]bool `json:"roles"`
	IssuedAt          int64           `json:"iat"`
	ExpiresAt         int64           `json:"exp"`
	Gen               int64           `json:"gen,omitempty"`
	CredentialVersion string          `json:"credentialVersion,omitempty"`
}

type tokenHeader struct {
	Alg string `json:"alg"`
	Typ string `json:"typ"`
}

func (t *tokenManager) issue(username string, globalAdmin bool, roles map[string]bool, ttlSeconds int, credentialVersion ...string) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now()
	header := tokenHeader{Alg: "HS256", Typ: "JWT"}
	headerJSON, _ := json.Marshal(header)
	tokenRoles := make(map[string]bool, len(roles))
	for k, v := range roles {
		tokenRoles[k] = v
	}
	if globalAdmin {
		tokenRoles[AdminRole] = true
	}
	claims := Claims{
		Username:    username,
		GlobalAdmin: globalAdmin,
		Roles:       tokenRoles,
		IssuedAt:    now.Unix(),
		ExpiresAt:   now.Add(time.Duration(ttlSeconds) * time.Second).Unix(),
		Gen:         t.nextGen,
	}
	if len(credentialVersion) != 0 {
		claims.CredentialVersion = credentialVersion[0]
	}
	claimsJSON, _ := json.Marshal(claims)
	encoded := base64.RawURLEncoding.EncodeToString(headerJSON) + "." + base64.RawURLEncoding.EncodeToString(claimsJSON)
	sig := t.sign(encoded)
	return encoded + "." + sig, nil
}

func (t *tokenManager) verify(token string) (Claims, error) {
	parts := strings.SplitN(token, ".", 3)
	if len(parts) != 3 {
		return Claims{}, ErrInvalidToken
	}
	encoded := parts[0] + "." + parts[1]
	expectedSig := t.sign(encoded)
	if subtle.ConstantTimeCompare([]byte(parts[2]), []byte(expectedSig)) != 1 {
		return Claims{}, ErrInvalidToken
	}
	claimsBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return Claims{}, ErrInvalidToken
	}
	var claims Claims
	if err := json.Unmarshal(claimsBytes, &claims); err != nil {
		return Claims{}, ErrInvalidToken
	}
	if time.Now().Unix() > claims.ExpiresAt {
		return Claims{}, ErrExpiredToken
	}
	t.mu.Lock()
	gen := t.revokedByUser[claims.Username]
	t.mu.Unlock()
	// Version-bound service tokens use the persisted password fingerprint
	// in Service.VerifyToken. Local generations are not shared by nodes and
	// must not reject a current token issued by another restored instance.
	if claims.CredentialVersion == "" && claims.Gen < gen {
		return Claims{}, ErrExpiredToken
	}
	return claims, nil
}

func (t *tokenManager) revokeUser(username string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.nextGen++
	t.revokedByUser[username] = t.nextGen
}

func (t *tokenManager) sign(encoded string) string {
	mac := hmac.New(sha256.New, t.secret)
	mac.Write([]byte(encoded))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// ParseAuthorization extracts the bearer token from an Authorization header.
func ParseAuthorization(header string) string {
	header = strings.TrimSpace(header)
	if header == "" {
		return ""
	}
	if !strings.HasPrefix(header, TokenPrefix) {
		return header
	}
	return strings.TrimSpace(strings.TrimPrefix(header, TokenPrefix))
}

package app

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/godeps/gonacos/pkg/auth"
	"github.com/godeps/gonacos/pkg/observability"
	"github.com/godeps/gonacos/pkg/protocol"
)

type authHandler struct {
	service *auth.Service
	audit   AuditLogger
}

func registerAuthRoutes(register func(string, string, http.HandlerFunc), service *auth.Service, throttle *LoginThrottle, audit AuditLogger, registry *observability.Registry) {
	h := authHandler{service: service, audit: audit}

	for _, base := range []string{"/v3/auth/user"} {
		register(http.MethodPost, base, h.createUser)
		register(http.MethodPost, base+"/admin", h.bootstrapAdmin)
		register(http.MethodDelete, base, h.deleteUser)
		register(http.MethodPut, base, h.updateUser)
		register(http.MethodGet, base+"/list", h.listUsers)
		register(http.MethodGet, base+"/search", h.searchUsers)
		loginHandler := h.login
		if throttle != nil {
			loginHandler = newLoginThrottleMiddleware(throttle, h.login, registry, audit).ServeHTTP
		}
		register(http.MethodPost, base+"/login", loginHandler)
	}
	// The official SDK expects an unwrapped v1 login response.
	sdkLogin := h.sdkLogin
	if throttle != nil {
		sdkLogin = newLoginThrottleMiddleware(throttle, h.sdkLogin, registry, audit).ServeHTTP
	}
	register(http.MethodPost, "/v1/auth/users/login", sdkLogin)
	for _, base := range []string{"/v3/auth/role"} {
		register(http.MethodPost, base, h.createRole)
		register(http.MethodDelete, base, h.deleteRole)
		register(http.MethodGet, base+"/list", h.listRoles)
		register(http.MethodGet, base+"/search", h.searchRoles)
	}
	for _, base := range []string{"/v3/auth/permission"} {
		register(http.MethodPost, base, h.createPermission)
		register(http.MethodDelete, base, h.deletePermission)
		register(http.MethodGet, base+"/list", h.listPermissions)
		register(http.MethodGet, base+"/has", h.hasPermission)
	}
}

func (h authHandler) createUser(w http.ResponseWriter, r *http.Request) {
	if !parseForm(w, r) {
		return
	}
	username := formValue(r, "username")
	user, err := h.service.CreateUserContext(r.Context(), username, formValue(r, "password"))
	if err != nil {
		auditLog(h.audit, r, AuditActionUserCreate, username, err.Error(), AuditResultFailure)
		writeAuthError(w, err)
		return
	}
	auditLog(h.audit, r, AuditActionUserCreate, user.Username, "", AuditResultSuccess)
	protocol.WriteResult(w, http.StatusOK, user.Username)
}

func (h authHandler) bootstrapAdmin(w http.ResponseWriter, r *http.Request) {
	if !parseForm(w, r) {
		return
	}
	user, err := h.service.BootstrapAdminContext(r.Context(), formValue(r, "password"))
	if err != nil {
		writeAuthError(w, err)
		return
	}
	protocol.WriteResult(w, http.StatusOK, user)
}

func (h authHandler) deleteUser(w http.ResponseWriter, r *http.Request) {
	if !parseForm(w, r) {
		return
	}
	username := formValue(r, "username")
	if err := h.service.DeleteUserContext(r.Context(), username); err != nil {
		auditLog(h.audit, r, AuditActionUserDelete, username, err.Error(), AuditResultFailure)
		writeAuthError(w, err)
		return
	}
	auditLog(h.audit, r, AuditActionUserDelete, username, "", AuditResultSuccess)
	protocol.WriteResult(w, http.StatusOK, "delete user ok!")
}

func (h authHandler) updateUser(w http.ResponseWriter, r *http.Request) {
	if !parseForm(w, r) {
		return
	}
	username := formValue(r, "username")
	if err := h.service.UpdateUserContext(r.Context(), username, formValue(r, "newPassword")); err != nil {
		auditLog(h.audit, r, AuditActionUserUpdate, username, err.Error(), AuditResultFailure)
		writeAuthError(w, err)
		return
	}
	auditLog(h.audit, r, AuditActionUserUpdate, username, "", AuditResultSuccess)
	protocol.WriteResult(w, http.StatusOK, "update password ok!")
}

func (h authHandler) listUsers(w http.ResponseWriter, r *http.Request) {
	if !parseForm(w, r) {
		return
	}
	page, err := h.service.ListUsersContext(r.Context(),
		parseInt(formValue(r, "pageNo"), 1),
		parseInt(formValue(r, "pageSize"), 100),
		formValue(r, "username"),
		formValue(r, "search"),
	)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	protocol.WriteResult(w, http.StatusOK, page)
}

func (h authHandler) searchUsers(w http.ResponseWriter, r *http.Request) {
	if !parseForm(w, r) {
		return
	}
	names, err := h.service.SearchUsersContext(r.Context(), formValue(r, "username"))
	if err != nil {
		writeAuthError(w, err)
		return
	}
	protocol.WriteResult(w, http.StatusOK, names)
}

func (h authHandler) login(w http.ResponseWriter, r *http.Request) {
	h.loginResponse(w, r, false)
}

func (h authHandler) sdkLogin(w http.ResponseWriter, r *http.Request) {
	h.loginResponse(w, r, true)
}

func (h authHandler) loginResponse(w http.ResponseWriter, r *http.Request, sdk bool) {
	if !parseForm(w, r) {
		auditLog(h.audit, r, AuditActionLoginFailed, "", "invalid form parameters", AuditResultFailure)
		return
	}
	username := formValue(r, "username")
	result, err := h.service.LoginContext(r.Context(), username, formValue(r, "password"))
	if err != nil {
		// Login runs before the auth middleware populates claims, so we
		// synthesize the event with the form-supplied username. The IP
		// still comes from the request.
		if h.audit != nil {
			event := withAuditUser(r, AuditActionLoginFailed, username)
			event.Result = AuditResultFailure
			event.Detail = err.Error()
			h.audit.Log(event)
		}
		writeAuthError(w, err)
		return
	}
	if h.audit != nil {
		event := withAuditUser(r, AuditActionLogin, username)
		event.Result = AuditResultSuccess
		h.audit.Log(event)
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set(auth.AuthorizationHeader, auth.TokenPrefix+result.AccessToken)
	if sdk {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(result)
		return
	}
	protocol.WriteResult(w, http.StatusOK, map[string]any{
		"accessToken": result.AccessToken,
		"tokenTtl":    result.TokenTTL,
		"globalAdmin": result.GlobalAdmin,
		"username":    result.Username,
	})
}

func (h authHandler) createRole(w http.ResponseWriter, r *http.Request) {
	if !parseForm(w, r) {
		return
	}
	role := formValue(r, "role")
	username := formValue(r, "username")
	if err := h.service.CreateRoleContext(r.Context(), role, username); err != nil {
		auditLog(h.audit, r, AuditActionRoleCreate, role, err.Error(), AuditResultFailure)
		writeAuthError(w, err)
		return
	}
	auditLog(h.audit, r, AuditActionRoleCreate, role, "user="+username, AuditResultSuccess)
	protocol.WriteResult(w, http.StatusOK, "add role ok!")
}

func (h authHandler) deleteRole(w http.ResponseWriter, r *http.Request) {
	if !parseForm(w, r) {
		return
	}
	role := formValue(r, "role")
	username := formValue(r, "username")
	if err := h.service.DeleteRoleContext(r.Context(), role, username); err != nil {
		auditLog(h.audit, r, AuditActionRoleDelete, role, err.Error(), AuditResultFailure)
		writeAuthError(w, err)
		return
	}
	auditLog(h.audit, r, AuditActionRoleDelete, role, "user="+username, AuditResultSuccess)
	protocol.WriteResult(w, http.StatusOK, "delete role ok!")
}

func (h authHandler) listRoles(w http.ResponseWriter, r *http.Request) {
	if !parseForm(w, r) {
		return
	}
	page, err := h.service.ListRolesContext(r.Context(),
		parseInt(formValue(r, "pageNo"), 1),
		parseInt(formValue(r, "pageSize"), 100),
		formValue(r, "username"),
		formValue(r, "role"),
		formValue(r, "search"),
	)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	protocol.WriteResult(w, http.StatusOK, page)
}

func (h authHandler) searchRoles(w http.ResponseWriter, r *http.Request) {
	if !parseForm(w, r) {
		return
	}
	names, err := h.service.SearchRolesContext(r.Context(), formValue(r, "role"))
	if err != nil {
		writeAuthError(w, err)
		return
	}
	protocol.WriteResult(w, http.StatusOK, names)
}

func (h authHandler) createPermission(w http.ResponseWriter, r *http.Request) {
	if !parseForm(w, r) {
		return
	}
	role := formValue(r, "role")
	resource := formValue(r, "resource")
	action := formValue(r, "action")
	if err := h.service.CreatePermissionContext(r.Context(), role, resource, action); err != nil {
		auditLog(h.audit, r, AuditActionPermissionCreate, role, err.Error(), AuditResultFailure)
		writeAuthError(w, err)
		return
	}
	auditLog(h.audit, r, AuditActionPermissionCreate, role, "resource="+resource+" action="+action, AuditResultSuccess)
	protocol.WriteResult(w, http.StatusOK, "add permission ok!")
}

func (h authHandler) deletePermission(w http.ResponseWriter, r *http.Request) {
	if !parseForm(w, r) {
		return
	}
	role := formValue(r, "role")
	resource := formValue(r, "resource")
	action := formValue(r, "action")
	if err := h.service.DeletePermissionContext(r.Context(), role, resource, action); err != nil {
		auditLog(h.audit, r, AuditActionPermissionDelete, role, err.Error(), AuditResultFailure)
		writeAuthError(w, err)
		return
	}
	auditLog(h.audit, r, AuditActionPermissionDelete, role, "resource="+resource+" action="+action, AuditResultSuccess)
	protocol.WriteResult(w, http.StatusOK, "delete permission ok!")
}

func (h authHandler) listPermissions(w http.ResponseWriter, r *http.Request) {
	if !parseForm(w, r) {
		return
	}
	page, err := h.service.ListPermissionsContext(r.Context(),
		parseInt(formValue(r, "pageNo"), 1),
		parseInt(formValue(r, "pageSize"), 100),
		formValue(r, "role"),
		formValue(r, "search"),
	)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	protocol.WriteResult(w, http.StatusOK, page)
}

func (h authHandler) hasPermission(w http.ResponseWriter, r *http.Request) {
	if !parseForm(w, r) {
		return
	}
	exists, err := h.service.HasPermissionContext(r.Context(), formValue(r, "role"), formValue(r, "resource"), formValue(r, "action"))
	if err != nil {
		writeAuthError(w, err)
		return
	}
	protocol.WriteResult(w, http.StatusOK, exists)
}

func writeAuthError(w http.ResponseWriter, err error) {
	if writeStateFailure(w, err) {
		return
	}
	status := http.StatusBadRequest
	code := protocol.CodeParameterValidateError
	switch {
	case errors.Is(err, auth.ErrMissingUsername),
		errors.Is(err, auth.ErrMissingPassword),
		errors.Is(err, auth.ErrMissingRole),
		errors.Is(err, auth.ErrMissingResource),
		errors.Is(err, auth.ErrMissingAction):
		code = protocol.CodeParameterMissing
	case errors.Is(err, auth.ErrUserNotFound),
		errors.Is(err, auth.ErrRoleNotFound),
		errors.Is(err, auth.ErrPermissionNotFound):
		status = http.StatusNotFound
		code = protocol.CodeNotFound
	case errors.Is(err, auth.ErrUserExists),
		errors.Is(err, auth.ErrRoleExists),
		errors.Is(err, auth.ErrPermissionExists),
		errors.Is(err, auth.ErrAdminExists):
		code = protocol.CodeConflict
	case errors.Is(err, auth.ErrInvalidCredentials),
		errors.Is(err, auth.ErrInvalidToken),
		errors.Is(err, auth.ErrExpiredToken),
		errors.Is(err, auth.ErrAccessDenied):
		status = http.StatusUnauthorized
		code = protocol.CodeAccessDenied
	}
	protocol.WriteError(w, status, protocol.Error{
		Code:    code,
		Message: err.Error(),
	})
}

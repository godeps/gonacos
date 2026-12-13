package server

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/godeps/gonacos/pkg/app"
	"github.com/godeps/gonacos/pkg/auth"
	grpcsrv "github.com/godeps/gonacos/pkg/protocol/grpc"
	"github.com/godeps/gonacos/pkg/store"
)

// requiredAuthGuard protects the normal server without changing the separate
// native config credential exchange. Each connection retains one principal;
// refreshed tokens for that principal replace its expired token for pushes.
type requiredAuthGuard struct {
	auth        *auth.Service
	audit       app.AuditLogger
	mu          sync.Mutex
	credentials map[string]connectionCredential
}

type connectionCredential struct{ username, token string }
type configScope struct {
	Tenant string `json:"tenant"`
	Group  string `json:"group"`
	DataID string `json:"dataId"`
}

func (g *requiredAuthGuard) forget(connectionID string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.credentials, connectionID)
}

func (g *requiredAuthGuard) connectionClaims(connectionID string) (auth.Claims, error) {
	g.mu.Lock()
	credential, ok := g.credentials[connectionID]
	g.mu.Unlock()
	if !ok {
		return auth.Claims{}, auth.ErrInvalidToken
	}
	return g.auth.VerifyToken(credential.token)
}

func (g *requiredAuthGuard) allowPush(connectionID, tenant, group, dataID string) bool {
	claims, err := g.connectionClaims(connectionID)
	return err == nil && g.auth.Authorize(claims, auth.ConfigResource(tenant, group, dataID), "r") == nil
}

func (g *requiredAuthGuard) allowServicePush(connectionID, tenant, group, serviceName string) bool {
	claims, err := g.connectionClaims(connectionID)
	return err == nil && claims.GlobalAdmin
}

func grpcAccessToken(req grpcsrv.Payload) string {
	if token := req.Metadata.Headers["accessToken"]; token != "" {
		return token
	}
	return auth.ParseAuthorization(req.Metadata.Headers[auth.AuthorizationHeader])
}

func openGRPCControl(typeName string) bool {
	switch typeName {
	case "ServerCheckRequest", "ConnectionSetupRequest", "HealthCheckRequest", "ClientDetectionRequest", "ConnectResetRequest",
		"ConfigChangeNotifyResponse", "NotifySubscriberResponse", "ClientDetectionResponse", "ConnectResetResponse":
		return true
	}
	return false
}

func (g *requiredAuthGuard) authorizeRequest(ctx context.Context, method string, req grpcsrv.Payload) error {
	typeName := strings.TrimSpace(req.Metadata.Type)
	if openGRPCControl(typeName) {
		return nil
	}
	if method != "/Request/request" {
		return g.rejectTransport(ctx, req, auth.Claims{}, grpcsrv.StatusPermissionDenied, "business request method denied")
	}
	token := grpcAccessToken(req)
	if token == "" {
		return g.reject(ctx, req, auth.Claims{}, grpcsrv.StatusUnauthenticated, "missing access token")
	}
	claims, err := g.auth.VerifyTokenContext(ctx, token)
	if err != nil {
		if isDurableStateFailure(err) {
			return g.reject(ctx, req, auth.Claims{}, grpcsrv.StatusUnavailable, "identity state unavailable")
		}
		return g.reject(ctx, req, auth.Claims{}, grpcsrv.StatusUnauthenticated, "invalid or expired access token")
	}
	switch typeName {
	case "ConfigQueryRequest", "ConfigPublishRequest", "ConfigRemoveRequest":
		var scope configScope
		if err := json.Unmarshal(req.Body.Value, &scope); err != nil || !validConfigScope(scope) {
			return g.reject(ctx, req, claims, grpcsrv.StatusInvalidArgument, "invalid config scope")
		}
		action := "r"
		if typeName != "ConfigQueryRequest" {
			action = "w"
		}
		if err := g.auth.AuthorizeContext(ctx, claims, auth.ConfigResource(scope.Tenant, scope.Group, scope.DataID), action); err != nil {
			if isDurableStateFailure(err) {
				return g.reject(ctx, req, claims, grpcsrv.StatusUnavailable, "identity state unavailable")
			}
			return g.reject(ctx, req, claims, grpcsrv.StatusPermissionDenied, "config scope denied")
		}
	case "ConfigBatchListenRequest":
		var listen struct {
			Contexts []configScope `json:"configListenContexts"`
		}
		if err := json.Unmarshal(req.Body.Value, &listen); err != nil {
			return g.reject(ctx, req, claims, grpcsrv.StatusInvalidArgument, "invalid listen request")
		}
		// Validate the entire batch before registering any subscription.
		for _, scope := range listen.Contexts {
			if !validConfigScope(scope) {
				return g.reject(ctx, req, claims, grpcsrv.StatusInvalidArgument, "invalid config scope")
			}
			if err := g.auth.AuthorizeContext(ctx, claims, auth.ConfigResource(scope.Tenant, scope.Group, scope.DataID), "r"); err != nil {
				if isDurableStateFailure(err) {
					return g.reject(ctx, req, claims, grpcsrv.StatusUnavailable, "identity state unavailable")
				}
				return g.reject(ctx, req, claims, grpcsrv.StatusPermissionDenied, "config scope denied")
			}
		}
	default:
		// Naming, AI, batch publish, and other APIs currently require admin.
		if !claims.GlobalAdmin {
			return g.reject(ctx, req, claims, grpcsrv.StatusPermissionDenied, "administrator required")
		}
	}
	if connectionID := grpcsrv.ConnectionIDFromContext(ctx); connectionID != "" {
		g.mu.Lock()
		if previous, ok := g.credentials[connectionID]; ok && previous.username != claims.Username {
			g.mu.Unlock()
			return g.reject(ctx, req, claims, grpcsrv.StatusPermissionDenied, "multiple users on one transport")
		}
		if g.credentials == nil {
			g.credentials = make(map[string]connectionCredential)
		}
		g.credentials[connectionID] = connectionCredential{username: claims.Username, token: token}
		g.mu.Unlock()
	}
	return nil
}

func validConfigScope(scope configScope) bool {
	return strings.TrimSpace(scope.Group) != "" && strings.TrimSpace(scope.DataID) != "" &&
		!strings.ContainsAny(strings.TrimSpace(scope.Tenant), " \t\r\n")
}

func (g *requiredAuthGuard) reject(ctx context.Context, req grpcsrv.Payload, claims auth.Claims, code int, detail string) error {
	cause := g.rejectTransport(ctx, req, claims, code, detail)
	responseType := rejectedResponseType(strings.TrimSpace(req.Metadata.Type))
	if responseType == "" {
		return cause
	}
	// Nacos RemoteRequestAuthFilter returns the handler's response class with
	// NO_RIGHT (403). A transport error makes SDKs reconnect a healthy
	// channel; older SDKs also retry a generic ErrorResponse.
	errorCode := 403
	if code == grpcsrv.StatusInvalidArgument {
		errorCode = 400
	} else if code == grpcsrv.StatusUnavailable {
		errorCode = 503
	}
	var request struct {
		RequestID string `json:"requestId"`
	}
	_ = json.Unmarshal(req.Body.Value, &request)
	body, _ := json.Marshal(struct {
		ResultCode int    `json:"resultCode"`
		ErrorCode  int    `json:"errorCode"`
		Success    bool   `json:"success"`
		Message    string `json:"message"`
		RequestID  string `json:"requestId"`
	}{ResultCode: 500, ErrorCode: errorCode, Message: detail, RequestID: request.RequestID})
	return &grpcsrv.ResponseError{
		Response: grpcsrv.Payload{
			Metadata: grpcsrv.Metadata{Type: responseType},
			Body:     grpcsrv.Any{TypeURL: "type.googleapis.com/" + responseType, Value: body},
		},
		Cause: cause,
	}
}

// Keep the exceptional response names consistent with RegisterConfigHandlers
// and RegisterNamingHandlers. Unknown types retain their transport error.
func rejectedResponseType(requestType string) string {
	switch requestType {
	case "ConfigBatchListenRequest":
		return "ConfigChangeBatchListenResponse"
	case "ServiceQueryRequest":
		return "QueryServiceResponse"
	case "ConfigQueryRequest", "ConfigPublishRequest", "ConfigRemoveRequest", "ConfigBatchPublishRequest",
		"InstanceRequest", "BatchInstanceRequest", "SubscribeServiceRequest", "ServiceListRequest",
		"NotifySubscriberRequest", "PromptRequest", "SkillRequest":
		return strings.TrimSuffix(requestType, "Request") + "Response"
	default:
		return ""
	}
}

func (g *requiredAuthGuard) rejectTransport(ctx context.Context, req grpcsrv.Payload, claims auth.Claims, code int, detail string) error {
	action := app.AuditActionAuthRejected
	if code == grpcsrv.StatusInvalidArgument || code == grpcsrv.StatusUnavailable {
		action = app.AuditActionRequestFailed
	}
	g.log(ctx, claims, action, req.Metadata.Type, detail, app.AuditResultFailure)
	return grpcsrv.NewStatusError(code, detail)
}

func (g *requiredAuthGuard) log(ctx context.Context, claims auth.Claims, action app.AuditAction, resource, detail string, result app.AuditResult) {
	if g.audit == nil {
		return
	}
	g.audit.Log(app.AuditEvent{
		Timestamp: time.Now(), Action: action, User: claims.Username,
		IP: grpcsrv.ClientIPFromContext(ctx), Resource: resource, Detail: detail, Result: result,
	})
}

// observeRequest runs after the handler. Permission approval alone is never
// recorded as a successful mutation. Bodies and tokens are excluded from logs.
func (g *requiredAuthGuard) observeRequest(ctx context.Context, method string, req, resp grpcsrv.Payload, requestErr error) {
	if openGRPCControl(strings.TrimSpace(req.Metadata.Type)) {
		return
	}
	claims, _ := g.auth.VerifyTokenContext(ctx, grpcAccessToken(req))
	var result struct {
		ResultCode int   `json:"resultCode"`
		Success    *bool `json:"success"`
	}
	decodeErr := json.Unmarshal(resp.Body.Value, &result)
	failed := requestErr != nil || decodeErr != nil || result.ResultCode >= 400 || (result.Success != nil && !*result.Success)
	action := app.AuditActionRequestFailed
	switch strings.TrimSpace(req.Metadata.Type) {
	case "ConfigPublishRequest", "ConfigBatchPublishRequest":
		action = app.AuditActionConfigPublish
	case "ConfigRemoveRequest":
		action = app.AuditActionConfigDelete
	default:
		if !failed {
			return
		}
	}
	resource := req.Metadata.Type
	var scope configScope
	if json.Unmarshal(req.Body.Value, &scope) == nil && validConfigScope(scope) {
		resource = auth.ConfigResource(scope.Tenant, scope.Group, scope.DataID)
	}
	outcome, detail := app.AuditResultSuccess, "grpc"
	if failed {
		outcome, detail = app.AuditResultFailure, "grpc request failed"
	}
	g.log(ctx, claims, action, resource, detail, outcome)
}

func isDurableStateFailure(err error) bool {
	return errors.Is(err, store.ErrStateUnavailable) || errors.Is(err, store.ErrStateNotFound) || errors.Is(err, store.ErrStateCorrupt)
}

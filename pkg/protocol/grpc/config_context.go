package grpc

import "context"

// ContextConfigAdapter allows embedders to pass request cancellation and
// deadlines through to configuration storage without changing ConfigAdapter.
type ContextConfigAdapter interface {
	PublishFromGRPCContext(context.Context, []byte) (any, error)
	QueryFromGRPCContext(context.Context, []byte) (any, error)
	RemoveFromGRPCContext(context.Context, []byte) (any, error)
	BatchPublishFromGRPCContext(context.Context, []byte) (any, error)
	BatchListenFromGRPCContext(context.Context, []byte, string, string) (any, error)
}

type contextConfigAdapter struct {
	ctx     context.Context
	adapter ContextConfigAdapter
}

func configForContext(adapter ConfigAdapter, ctx context.Context) ConfigAdapter {
	if contextual, ok := adapter.(ContextConfigAdapter); ok {
		return contextConfigAdapter{ctx: ctx, adapter: contextual}
	}
	return adapter
}

func (a contextConfigAdapter) PublishFromGRPC(body []byte) (any, error) {
	return a.adapter.PublishFromGRPCContext(a.ctx, body)
}
func (a contextConfigAdapter) QueryFromGRPC(body []byte) (any, error) {
	return a.adapter.QueryFromGRPCContext(a.ctx, body)
}
func (a contextConfigAdapter) RemoveFromGRPC(body []byte) (any, error) {
	return a.adapter.RemoveFromGRPCContext(a.ctx, body)
}
func (a contextConfigAdapter) BatchPublishFromGRPC(body []byte) (any, error) {
	return a.adapter.BatchPublishFromGRPCContext(a.ctx, body)
}
func (a contextConfigAdapter) BatchListenFromGRPC(body []byte, connectionID, clientIP string) (any, error) {
	return a.adapter.BatchListenFromGRPCContext(a.ctx, body, connectionID, clientIP)
}

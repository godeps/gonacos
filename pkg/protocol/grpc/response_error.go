package grpc

// ResponseError rejects a unary request with a Nacos business response while
// preserving its cause for audit and status inspection. AuthorizeRequest may
// return this error when the RPC itself succeeded but the operation was denied.
// Streaming authorization and ordinary errors retain their gRPC status behavior.
type ResponseError struct {
	Response Payload
	Cause    error
}

func (e *ResponseError) Error() string {
	if e.Cause != nil {
		return e.Cause.Error()
	}
	return "nacos request rejected"
}

func (e *ResponseError) Unwrap() error { return e.Cause }

package tool

import "context"

// ImageSink receives the inline images (base64 + MIME) a tool returned next
// to its text result. Tool results cross the executor boundary as a string,
// so image bytes need a side channel: a caller that wants them (the repl's
// per-Execute evidence queue) puts a sink in the context; MCPTool hands every
// image block over through ImageSinkFrom. No sink means nobody collects.
type ImageSink interface {
	AddImage(mime, dataB64 string)
}

type imageSinkKey struct{}

// WithImageSink returns a context whose tool calls deliver inline images to sink.
func WithImageSink(ctx context.Context, sink ImageSink) context.Context {
	return context.WithValue(ctx, imageSinkKey{}, sink)
}

// ImageSinkFrom returns the sink carried by ctx, or nil when the caller
// collects nothing (the direct model path, js hooks).
func ImageSinkFrom(ctx context.Context) ImageSink {
	sink, _ := ctx.Value(imageSinkKey{}).(ImageSink)
	return sink
}

// Generate directive for the COM vtable layer: regenerates both
// pkg/cua/engine/uia/vt_gen.go and pkg/cua/engine/launch/vt_gen.go from the
// vendored MIDL headers in this package's testdata/. The file carries no
// build tag on purpose — go generate must find it on Linux.
package uia

//go:generate go run github.com/liuy/gbot/pkg/cua/uia-gen

//go:build !cgo || (!linux && !darwin)

package native

import (
	"context"
	"fmt"
)

type Pipeline struct{}

func Open(context.Context, Config, Callbacks) (*Pipeline, Info, error) {
	return nil, Info{}, fmt.Errorf("sample requires cgo and FFmpeg development libraries on Linux or macOS")
}
func (*Pipeline) Next() (int64, bool, error) { return 0, false, nil }
func (*Pipeline) Process() error             { return nil }
func (*Pipeline) Finish() error              { return nil }
func (*Pipeline) Stats() Stats               { return Stats{} }
func (*Pipeline) Close()                     {}

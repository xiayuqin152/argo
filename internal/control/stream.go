package control

import (
	"context"
	"fmt"
)

// Chunk is an acknowledged piece of binary output, JSON-encoded as base64.
// A response with a chunk is followed by more chunks and one final response.
type Chunk struct {
	Seq    int64  `json:"seq"`
	Stream string `json:"stream"`
	Data   []byte `json:"data"`
}
type emitKey struct{}
type emitFunc func(context.Context, Chunk) error

func Emit(ctx context.Context, stream string, data []byte) error {
	if (stream != "stdout" && stream != "stderr") || len(data) > 16<<10 {
		return fmt.Errorf("工具输出块无效")
	}
	emit, ok := ctx.Value(emitKey{}).(emitFunc)
	if !ok {
		return fmt.Errorf("当前调用没有流式输出接收端")
	}
	return emit(ctx, Chunk{Stream: stream, Data: data})
}

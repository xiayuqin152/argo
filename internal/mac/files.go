package mac

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
)

// CallFunc runs one op (the CLI sends it over the control socket).
type CallFunc func(ctx context.Context, op string, args map[string]any) (*Reply, error)

// ReadFile reads a whole Mac file (≤ MaxFile) in MaxChunk pieces.
func ReadFile(ctx context.Context, call CallFunc, path string) ([]byte, error) {
	var out []byte
	size := int64(MaxFile)
	var version string
	for {
		// A short chunk can leave the next offset unaligned. Never request
		// beyond the file (or beyond MaxFile before we know its size).
		length := min(MaxChunk, int(size)-len(out))
		rep, err := call(ctx, "fs.read", map[string]any{"path": path, "offset": len(out), "length": length})
		if err != nil {
			return nil, err
		}
		var r struct {
			Data    string `json:"data"`
			Offset  *int   `json:"offset"`
			Size    int64  `json:"size"`
			Version string `json:"version"`
		}
		if err := json.Unmarshal(rep.Result, &r); err != nil {
			return nil, failed("Argo 客户端返回的文件内容无效")
		}
		if r.Size > MaxFile {
			return nil, failed("文件 %d 字节，超过 %d MiB 上限", r.Size, MaxFile>>20)
		}
		if r.Offset != nil && *r.Offset != len(out) {
			return nil, failed("文件分块偏移不一致，请重试")
		}
		b, err := base64.StdEncoding.DecodeString(r.Data)
		if err != nil {
			return nil, failed("Argo 客户端返回的文件内容不是 base64")
		}
		// Older hosts omit version on every chunk. A switch in either
		// direction also breaks continuity with the first chunk.
		if len(out) == 0 {
			size, version = r.Size, r.Version
		}
		if r.Size != size || r.Version != version || int64(len(out)+len(b)) > size {
			return nil, failed("文件在读取过程中变了，请重试")
		}
		out = append(out, b...)
		if int64(len(out)) == size {
			return out, nil
		}
		if len(b) == 0 {
			return nil, failed("文件在读取过程中变短了，请重试")
		}
	}
}

// WriteFile writes data to a Mac file in MaxChunk pieces under one upload
// id; the Mac app replaces the file only when the last piece arrived.
func WriteFile(ctx context.Context, call CallFunc, path string, data []byte, overwrite bool) (*Reply, error) {
	if len(data) > MaxFile {
		return nil, usage("最多写 %d MiB", MaxFile>>20)
	}
	var id [12]byte
	if _, err := rand.Read(id[:]); err != nil {
		return nil, err
	}
	upload := hex.EncodeToString(id[:])
	off := 0
	for {
		end := min(off+MaxChunk, len(data))
		rep, err := call(ctx, "fs.write", map[string]any{
			"path": path, "data": base64.StdEncoding.EncodeToString(data[off:end]),
			"offset": off, "total": len(data), "upload": upload, "overwrite": overwrite,
		})
		if err != nil {
			return nil, err
		}
		off = end
		if off == len(data) {
			return rep, nil
		}
	}
}

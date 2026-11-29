package main

import (
	"context"
	"errors"

	"loom/internal/index"
)

var errServerStarting = errors.New("Argo 正在启动，代码索引尚不可用")

// A surviving VS Code can reconnect as soon as newFeatures binds the bridge,
// before server.New and features.start have published the new index manager.
type lazyIndex struct{ f *features }

func (l lazyIndex) manager() (*index.Manager, error) {
	s := l.f.srv.Load()
	if s == nil {
		return nil, errServerStarting
	}
	return s.Index(), nil
}

func (l lazyIndex) Ensure(root string) error {
	m, err := l.manager()
	if err != nil {
		return err
	}
	return m.Refresh(root)
}

func (l lazyIndex) Update(root string, paths []string) error {
	m, err := l.manager()
	if err != nil {
		return err
	}
	return m.Update(root, paths)
}

func (l lazyIndex) Symbols(ctx context.Context, q string, roots []string, limit int) ([]index.Match, error) {
	m, err := l.manager()
	if err != nil {
		return nil, err
	}
	return m.Symbols(ctx, q, roots, limit)
}

func (l lazyIndex) Definition(ctx context.Context, path string, content []byte, line, column int, roots []string) ([]index.Match, error) {
	m, err := l.manager()
	if err != nil {
		return nil, err
	}
	return m.Definition(ctx, path, content, line, column, roots)
}

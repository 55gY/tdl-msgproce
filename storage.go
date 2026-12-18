package main

import (
	"context"
	"encoding/json"
	"os"
	"sync"

	"github.com/iyear/tdl/core/storage"
)

// fileStorage 是落盘的 storage.Storage 实现，供 forward 断点续传
// checkpoint 持久化：任务中断（报错/进程重启）后重发同一链接自动续传。
type fileStorage struct {
	mu   sync.Mutex
	path string
	data map[string][]byte
}

func newFileStorage(path string) *fileStorage {
	s := &fileStorage{path: path, data: make(map[string][]byte)}
	if raw, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(raw, &s.data)
	}
	return s
}

func (s *fileStorage) Get(_ context.Context, key string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.data[key]
	if !ok {
		return nil, storage.ErrNotFound
	}
	return v, nil
}

func (s *fileStorage) Set(_ context.Context, key string, value []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data[key] = value
	return s.flushLocked()
}

func (s *fileStorage) Delete(_ context.Context, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.data, key)
	return s.flushLocked()
}

// flushLocked 原子写盘：先写临时文件再 rename，防进程被杀写坏。
func (s *fileStorage) flushLocked() error {
	raw, err := json.Marshal(s.data)
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

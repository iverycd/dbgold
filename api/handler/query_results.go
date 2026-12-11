package handler

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"sync"
	"sync/atomic"
)

// A sparse offset index makes random page reads independent of preceding pages.
// Only complete blocks are exposed to readers, including the final short block.
const resultBlockRows = 64

type querySpool struct {
	received atomic.Int64
	mu       sync.RWMutex
	path     string
	file     *os.File
	offsets  []int64
	starts   []int
	size     int64
	count    int
	block    bytes.Buffer
	pending  int
	failure  error
}

func newQuerySpool(dir string) (*querySpool, error) {
	f, err := os.CreateTemp(dir, "rows-")
	if err != nil {
		return nil, err
	}
	return &querySpool{path: f.Name(), file: f}, nil
}

// Exactly one execution goroutine appends rows. Paging only reads published
// offsets and never shares the writer's file offset.
func (s *querySpool) append(values []any) error {
	s.received.Add(1)
	if s.failure != nil {
		return s.failure
	}
	data, err := json.Marshal(values)
	if err != nil {
		return err
	}
	s.block.Write(data)
	s.block.WriteByte('\n')
	s.pending++
	if s.pending >= resultBlockRows || s.block.Len() >= 1<<20 {
		return s.flush()
	}
	return nil
}

func (s *querySpool) flush() error {
	if s.pending == 0 || s.failure != nil {
		return s.failure
	}
	n, err := s.file.Write(s.block.Bytes())
	if err == nil && n != s.block.Len() {
		err = io.ErrShortWrite
	}
	if err != nil {
		s.failure = err
		return err
	}
	s.mu.Lock()
	s.offsets = append(s.offsets, s.size)
	s.starts = append(s.starts, s.count)
	s.size += int64(n)
	s.count += s.pending
	s.mu.Unlock()
	s.block.Reset()
	s.pending = 0
	return nil
}

func (s *querySpool) finish() error {
	err := s.flush()
	closeErr := s.file.Close()
	if err != nil {
		return err
	}
	return closeErr
}
func (s *querySpool) length() int { s.mu.RLock(); defer s.mu.RUnlock(); return s.count }

func (s *querySpool) page(offset, limit int) ([]json.RawMessage, int, error) {
	s.mu.RLock()
	count := s.count
	if offset >= count {
		s.mu.RUnlock()
		return []json.RawMessage{}, count, nil
	}
	i := sort.Search(len(s.starts), func(i int) bool { return s.starts[i] > offset }) - 1
	pos, first, end := s.offsets[i], s.starts[i], s.size
	s.mu.RUnlock()
	f, err := os.Open(s.path)
	if err != nil {
		return nil, count, err
	}
	defer f.Close()
	reader := bufio.NewReader(io.NewSectionReader(f, pos, end-pos))
	rows := make([]json.RawMessage, 0, min(limit, count-offset))
	for line := first; line < count && len(rows) < limit; line++ {
		data, err := reader.ReadBytes('\n')
		if err != nil {
			return nil, count, fmt.Errorf("读取临时结果: %w", err)
		}
		if line >= offset {
			rows = append(rows, json.RawMessage(data[:len(data)-1]))
		}
	}
	return rows, count, nil
}

package cdc

import (
	"context"
	"sync"
)

type control struct {
	apply         sync.Mutex
	wake          context.CancelFunc
	cancel        context.CancelFunc
	action        string
	cutover       *Position
	refreshStatus bool
}
type JobRegistry struct {
	mu   sync.Mutex
	jobs map[string]*control
}

var Registry = &JobRegistry{jobs: map[string]*control{}}

func (r *JobRegistry) Register(id string) (context.Context, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.jobs[id]; ok {
		return nil, context.Canceled
	}
	ctx, cancel := context.WithCancel(context.Background())
	r.jobs[id] = &control{cancel: cancel}
	return ctx, nil
}
func (r *JobRegistry) Cancel(id, action string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	j := r.jobs[id]
	if j == nil || j.action != "" {
		return false
	}
	if action == "pause" && j.cutover != nil {
		return false
	}
	j.action = action
	j.cancel()
	return true
}

func (r *JobRegistry) RequestCutover(id string, p Position) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	j := r.jobs[id]
	if j == nil || j.action != "" {
		return false
	}
	cp := p
	j.cutover = &cp
	if j.wake != nil {
		j.wake()
	}
	return true
}

func (r *JobRegistry) CutoverBoundary(id string) (Position, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	j := r.jobs[id]
	if j == nil || j.cutover == nil {
		return Position{}, false
	}
	return *j.cutover, true
}

// The live runner must republish its status after cancellation, even
// when it never observed the old boundary before it was cleared.
func (r *JobRegistry) publication(id string) (Position, bool, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	job := r.jobs[id]
	if job == nil {
		return Position{}, false, false
	}
	refresh := job.refreshStatus
	job.refreshStatus = false
	if job.cutover == nil {
		return Position{}, false, refresh
	}
	return *job.cutover, true, refresh
}

func (r *JobRegistry) ClearCutover(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	j := r.jobs[id]
	if j == nil {
		return false
	}
	j.cutover = nil
	j.refreshStatus = true
	if j.wake != nil {
		j.wake()
	}
	return true
}
func (r *JobRegistry) Remove(id string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	j := r.jobs[id]
	if j == nil {
		return ""
	}
	delete(r.jobs, id)
	j.cancel()
	return j.action
}
func (r *JobRegistry) Running(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.jobs[id] != nil
}

// LockApply serializes the last boundary check before applying a transaction
// with sampling and registering a cutover. Never hold the registry-wide mutex
// during database I/O. A low-level runner need not be registered.
func (r *JobRegistry) LockApply(id string) func() {
	r.mu.Lock()
	job := r.jobs[id]
	r.mu.Unlock()
	if job == nil {
		return func() {}
	}
	job.apply.Lock()
	return job.apply.Unlock
}

// A cutover must not wait for an unrelated business event on an idle
// source. This interrupt only cancels GetEvent, never the target transaction.
func (r *JobRegistry) eventWait(ctx context.Context, id string) (context.Context, context.CancelFunc) {
	wait, cancel := context.WithCancel(ctx)
	r.mu.Lock()
	if job := r.jobs[id]; job != nil {
		job.wake = cancel
	}
	r.mu.Unlock()
	return wait, cancel
}

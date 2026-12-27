package download

import "sync"

// ShareSlots couples dispatch only. Task journals, checkpoints and file ownership
// stay in their respective stores. Call before starting either dispatcher.
func ShareSlots(normal, priority *Manager) {
	if normal == nil || priority == nil {
		return
	}
	s := &sharedSlots{normal: normal, priority: priority, limit: normal.dlSettings.MaxConcurrentTasks, active: make(map[string]bool)}
	normal.slots, priority.slots = s, s
}

type sharedSlots struct {
	mu                             sync.Mutex
	normal, priority               *Manager
	limit, burst                   int
	normalWaiting, priorityWaiting bool
	active                         map[string]bool
}

func (s *sharedSlots) resize(limit int) {
	s.mu.Lock()
	s.limit = limit
	s.mu.Unlock()
	s.priority.notifyWake()
}

// A blocked or paused queue must never reserve capacity. Wake via nonblocking
// channels only, without taking the other manager's lock.
func (s *sharedSlots) idle(m *Manager) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if m == s.normal && s.normalWaiting {
		s.normalWaiting = false
		s.priority.notifyWake()
	}
	if m == s.priority && s.priorityWaiting {
		s.priorityWaiting = false
		s.normal.notifyWake()
	}
}

func (s *sharedSlots) acquire(m *Manager, t Task) bool {
	if s == nil {
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active[taskSlotKey(t)] {
		return false
	}
	priority := m == s.priority
	if priority {
		s.priorityWaiting = true
	} else {
		s.normalWaiting = true
	}
	if len(s.active) >= s.limit {
		return false
	}
	// After four consecutive priority starts, give the standard queue an
	// opportunity to claim a released slot. It can retry if its queue is empty.
	if priority && s.burst >= 4 {
		s.burst = 0
		s.priorityWaiting = false
		s.priority.notifyWake()
		s.normal.notifyWake()
		return false
	}
	if priority {
		s.priorityWaiting = false
		s.burst++
	} else {
		s.normalWaiting = false
		s.burst = 0
	}
	s.active[taskSlotKey(t)] = true
	return true
}

func taskSlotKey(t Task) string { return string(normalizeDownloadSite(t.Site)) + ":" + t.ItemKey }

func (s *sharedSlots) busy(key string) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.active[key]
}

func (s *sharedSlots) release(t Task) {
	if s == nil {
		return
	}
	s.mu.Lock()
	delete(s.active, taskSlotKey(t))
	s.mu.Unlock()
	s.priority.notifyWake()
	s.normal.notifyWake()
}

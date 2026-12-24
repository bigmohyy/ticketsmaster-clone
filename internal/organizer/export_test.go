package organizer

// setHooks sets the members service's test hooks (testHooks): test code
// only, so production never has them.
func (m *Members) setHooks(h testHooks) { m.hooks = h }

// setHooks sets the releases service's test hooks (releaseHooks).
func (s *Releases) setHooks(h releaseHooks) { s.hooks = h }

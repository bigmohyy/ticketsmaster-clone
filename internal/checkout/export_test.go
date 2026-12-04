package checkout

// setHooks sets the service's test hooks (testHooks): test code only, so
// production never has them.
func (s *Service) setHooks(h testHooks) { s.hooks = h }

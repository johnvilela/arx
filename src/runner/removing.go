package runner

// removal tells that Remove works on a service, until the function that it
// returns runs. A service can stay in the state Deleting with no work on it:
// after Docker refused, or when arx stopped in the middle.
func (r *Runner) removal(serviceID int64) (end func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.removals == nil {
		r.removals = map[int64]int{}
	}
	r.removals[serviceID]++
	return func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.removals[serviceID]--; r.removals[serviceID] == 0 {
			delete(r.removals, serviceID)
		}
	}
}

// Removing tells that Remove works on the service now.
func (r *Runner) Removing(serviceID int64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.removals[serviceID] > 0
}

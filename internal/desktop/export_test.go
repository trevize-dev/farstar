//go:build unix

package desktop

// Abandon closes the pipe the process group's watchdog reads, which is what
// happens when the process holding the Manager dies without calling Stop.
func Abandon(m *Manager) {
	m.mu.Lock()
	st := m.run
	m.mu.Unlock()
	if st != nil {
		_ = st.watchdogPipe.Close()
	}
}

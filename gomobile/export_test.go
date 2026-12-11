package gomobile

// RegistrySize is the number of documents the listener registry has a key
// for.
func RegistrySize() int {
	registry.mu.Lock()
	defer registry.mu.Unlock()
	return len(registry.m)
}

//go:build !amd64 || purego || race

package engine

func (c *Cache) prefetch(hash uint64) {}

func (s *v2State) prefetchChild(tt *Cache, key uint64) {}

package engine

import "unsafe"

// Align the pointer-free Go heap storage to a cluster or huge page boundary.
func alignedTTRegion(size, alignment int) []byte {
	storage := make([]byte, size+alignment-1)
	address := uintptr(unsafe.Pointer(&storage[0]))
	offset := int(-address & uintptr(alignment-1))
	return storage[offset : offset+size : offset+size]
}

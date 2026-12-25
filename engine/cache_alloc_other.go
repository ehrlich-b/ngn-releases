//go:build !linux

package engine

import "unsafe"

func allocateTTClusters(clusters int) []ttCluster {
	region := alignedTTRegion(clusters*ttClusterBytes, ttClusterBytes)
	return unsafe.Slice((*ttCluster)(unsafe.Pointer(&region[0])), clusters)
}

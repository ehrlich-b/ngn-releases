package engine

import (
	"math/bits"
	"sync"
)

type NodeType uint8

const (
	Exact      NodeType = 1
	UpperBound NodeType = 2
	LowerBound NodeType = 3
)

type TTMode uint8

const (
	TTDirect TTMode = iota
	TTSynchronized
)

const (
	DEFAULT_CACHE_SIZE        = 128
	ttWays                    = 4
	ttRecordBytes             = 16
	ttClusterBytes            = ttWays * ttRecordBytes
	ttStripeCount             = 256
	ttMoveMask         uint64 = 1<<27 - 1
	ttOccupied         uint64 = 1 << 61
)

// A cluster contains four full-key records in 64 bytes. The engine's valid
// moves use 27 bits. Full keys avoid introducing truncated-key false hits.
// Payload: score[0:16], depth[16:23], generation[23:31], PV[31],
// move[32:59], bound[59:61], occupied[61]. The last two bits are unused.
// This layout and retention rule were designed for NGN, without source code
// from another engine. Clusters and depth/recency preference are public ideas.
type ttCluster struct {
	keys     [ttWays]uint64
	payloads [ttWays]uint64
}

type Cache struct {
	clusters []ttCluster
	size     int
	length   uint64
	mask     uint
	age      uint16
	mode     TTMode
	ageMu    sync.Mutex
	stripes  [ttStripeCount]sync.Mutex
}

func Pack(move Move, score int16, depth int8, bound NodeType, age uint16, pv bool) uint64 {
	if depth < 0 {
		depth = 0
	}
	data := uint64(uint16(score)) | uint64(depth)<<16 | uint64(age&255)<<23 |
		(uint64(move)&ttMoveMask)<<32 | uint64(bound&3)<<59 | ttOccupied
	if pv {
		data |= 1 << 31
	}
	return data
}

func Unpack(data uint64) (Move, int16, int8, NodeType, uint16, bool) {
	moveAndBound, evalAndFlags := uint32(data>>32), uint32(data)
	return Move(moveAndBound & uint32(ttMoveMask)), int16(evalAndFlags), int8(evalAndFlags >> 16 & 127),
		NodeType(moveAndBound >> 27 & 3), uint16(evalAndFlags >> 23 & 255), int32(evalAndFlags) < 0
}

func RoundPowerOfTwo(n int) int {
	if n <= 1 {
		return 1
	}
	return 1 << (bits.Len(uint(n)) - 1)
}

func NewCache(megabytes int) *Cache { return newCacheWithMode(megabytes, TTDirect) }
func newCacheWithMode(megabytes int, mode TTMode) *Cache {
	if megabytes <= 0 {
		return nil
	}
	clusters := RoundPowerOfTwo(megabytes * 1024 * 1024 / ttClusterBytes)
	return &Cache{clusters: allocateTTClusters(clusters), size: megabytes, length: uint64(clusters * ttWays), mask: uint(clusters - 1), mode: mode}
}
func (c *Cache) Size() int              { return c.size }
func (c *Cache) index(hash uint64) uint { return uint(hash) & c.mask }

// Clear is called only with the receiver's search session quiescent.
func (c *Cache) Clear() { clear(c.clusters); c.age = 0 }
func (c *Cache) AdvanceAge() {
	if c.mode == TTSynchronized {
		c.ageMu.Lock()
		defer c.ageMu.Unlock()
	}
	c.age = (c.age + 1) & 255
}
func (c *Cache) generation() uint16 {
	if c.mode == TTSynchronized {
		c.ageMu.Lock()
		defer c.ageMu.Unlock()
	}
	return c.age
}

// Retention is measured in quarter-plies. Each elapsed search ages a record
// by two plies; an exact bound and PV add half/quarter ply respectively.
// The capped modular distance makes wraparound deterministic.
func ttRetention(data uint64, current uint16) int {
	_, _, depth, bound, age, pv := Unpack(data)
	distance := int((current - age) & 255)
	if distance > 31 {
		distance = 31
	}
	value := 4*int(depth) - 8*distance
	if bound == Exact {
		value += 2
	}
	if pv {
		value++
	}
	return value
}

func (c *Cache) Set(hash uint64, move Move, score int16, depth int8, bound NodeType, pv bool) {
	c.set(hash, move, score, depth, bound, pv, false)
}

func (c *Cache) setV2(hash uint64, move Move, score int16, depth int8, bound NodeType, pv bool) {
	c.set(hash, move, score, depth, bound, pv, v2TTReplaceMiss != 0)
}

func (c *Cache) set(hash uint64, move Move, score int16, depth int8, bound NodeType, pv, replaceMiss bool) {
	current := c.generation()
	bucket := c.index(hash)
	if c.mode == TTSynchronized {
		lock := &c.stripes[bucket%ttStripeCount]
		lock.Lock()
		defer lock.Unlock()
	}
	incoming := Pack(move, score, depth, bound, current, pv)
	cluster := &c.clusters[bucket]
	victim := 0
	weakest := int(^uint(0) >> 1)
	for i, old := range &cluster.payloads {
		if old&ttOccupied == 0 {
			victim = i
			weakest = -1 << 30
			continue
		}
		quality := ttRetention(old, current)
		if cluster.keys[i] == hash {
			// A matching position gets a two-ply refresh window: its latest
			// completed search can change the useful bound and move without
			// needing to exceed the retained search depth.
			if ttRetention(incoming, current)+8 >= quality {
				if move == EmptyMove {
					incoming |= old & (ttMoveMask << 32)
				}
				cluster.payloads[i] = incoming
			} else {
				// A rejected shallow update still proves the entry is current.
				cluster.payloads[i] = (old &^ (uint64(255) << 23)) | uint64(current)<<23
			}
			return
		}
		if quality < weakest {
			victim = i
			weakest = quality
		}
	}
	if replaceMiss || ttRetention(incoming, current) >= weakest {
		cluster.keys[victim], cluster.payloads[victim] = hash, incoming
	}
}

// Probe keys in way order and load the payload only for a matching key.
// The occupancy bit distinguishes a stored zero key from an empty slot.
func probeTTCluster(cluster *ttCluster, hash uint64) uint64 {
	if cluster.keys[0] == hash {
		if payload := cluster.payloads[0]; payload&ttOccupied != 0 {
			return payload
		}
	}
	for i := 1; i < ttWays; i++ {
		if cluster.keys[i] == hash {
			if payload := cluster.payloads[i]; payload&ttOccupied != 0 {
				return payload
			}
		}
	}
	return 0
}

func ttProbeResult(data uint64) (Move, int16, int8, NodeType, bool, bool) {
	if data == 0 {
		return EmptyMove, 0, 0, 0, false, false
	}
	move, score, depth, bound, _, pv := Unpack(data)
	return move, score, depth, bound, true, pv
}

func (c *Cache) Get(hash uint64) (Move, int16, int8, NodeType, bool, bool) {
	bucket := c.index(hash)
	if c.mode == TTSynchronized {
		return c.getSynchronized(hash, bucket)
	}
	cluster := &c.clusters[bucket]
	// Keep the ordered probe and unpack in the direct path. An unoccupied
	// key match, including an empty zero-key way, falls through to later ways.
	var payload uint64
	switch {
	case cluster.keys[0] == hash && cluster.payloads[0]&ttOccupied != 0:
		payload = cluster.payloads[0]
	case cluster.keys[1] == hash && cluster.payloads[1]&ttOccupied != 0:
		payload = cluster.payloads[1]
	case cluster.keys[2] == hash && cluster.payloads[2]&ttOccupied != 0:
		payload = cluster.payloads[2]
	case cluster.keys[3] == hash && cluster.payloads[3]&ttOccupied != 0:
		payload = cluster.payloads[3]
	}
	return ttProbeResult(payload)
}

// Keep the lock's deferred cleanup off the direct, single-worker probe path.
func (c *Cache) getSynchronized(hash uint64, bucket uint) (Move, int16, int8, NodeType, bool, bool) {
	lock := &c.stripes[bucket%ttStripeCount]
	lock.Lock()
	defer lock.Unlock()
	cluster := &c.clusters[bucket]
	return ttProbeResult(probeTTCluster(cluster, hash))
}

// UCI hashfull samples 256 evenly spaced clusters across the allocation,
// reporting the per-mille fraction carrying this search's generation.
func (c *Cache) Consumed() int {
	current := c.generation()
	clusters := len(c.clusters)
	samples := min(256, clusters)
	stride := clusters / samples
	occupied := 0
	for bucket := 0; bucket < clusters; bucket += stride {
		if c.mode == TTSynchronized {
			c.stripes[bucket%ttStripeCount].Lock()
		}
		for _, data := range &c.clusters[bucket].payloads {
			if data&ttOccupied != 0 && uint16(data>>23&255) == current {
				occupied++
			}
		}
		if c.mode == TTSynchronized {
			c.stripes[bucket%ttStripeCount].Unlock()
		}
	}
	return occupied * 1000 / (samples * ttWays)
}

package cloudsync

import (
	"fmt"
	"math"
	"sync"
	"time"
)

// HLC 是混合逻辑时钟：墙钟提供近似时间，计数器与设备 id 提供确定性全序。
type HLC struct {
	Wall    int64  `json:"wall"`
	Counter uint32 `json:"counter"`
	Device  string `json:"device"`
}

func (h HLC) IsZero() bool { return h.Wall == 0 && h.Counter == 0 && h.Device == "" }

// Compare 返回 -1/0/1；设备 id 只用于打破完全相同的时钟值。
func (h HLC) Compare(other HLC) int {
	switch {
	case h.Wall < other.Wall:
		return -1
	case h.Wall > other.Wall:
		return 1
	case h.Counter < other.Counter:
		return -1
	case h.Counter > other.Counter:
		return 1
	case h.Device < other.Device:
		return -1
	case h.Device > other.Device:
		return 1
	default:
		return 0
	}
}

func (h HLC) String() string {
	return fmt.Sprintf("%d.%d.%s", h.Wall, h.Counter, h.Device)
}

// Clock 生成并推进本机 HLC。now 可注入，便于测试。
type Clock struct {
	mu      sync.Mutex
	wall    int64
	counter uint32
	device  string
	now     func() time.Time
}

func NewClock(device string, now func() time.Time) *Clock {
	if now == nil {
		now = time.Now
	}
	return &Clock{device: device, now: now}
}

func (c *Clock) Device() string { return c.device }

func (c *Clock) Last() HLC {
	c.mu.Lock()
	defer c.mu.Unlock()
	return HLC{Wall: c.wall, Counter: c.counter, Device: c.device}
}

// Now 产生一个本地事件时间戳；同一毫秒内递增 counter。
func (c *Clock) Now() HLC {
	c.mu.Lock()
	defer c.mu.Unlock()
	wall := c.now().UnixMilli()
	if wall > c.wall {
		c.wall = wall
		c.counter = 0
	} else {
		c.advanceCounterLocked()
	}
	return HLC{Wall: c.wall, Counter: c.counter, Device: c.device}
}

// Observe 吸收远端时钟，保证之后产生的本地事件排在远端事件之后。
func (c *Clock) Observe(remote HLC) {
	if remote.IsZero() {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now().UnixMilli()
	maxWall := max(c.wall, remote.Wall, now)
	switch {
	case maxWall == c.wall && maxWall == remote.Wall:
		c.wall = maxWall
		if remote.Counter > c.counter {
			c.counter = remote.Counter
		}
		c.advanceCounterLocked()
	case maxWall == c.wall:
		c.wall = maxWall
		c.advanceCounterLocked()
	case maxWall == remote.Wall:
		c.wall = maxWall
		c.counter = remote.Counter
		c.advanceCounterLocked()
	default:
		c.wall = maxWall
		c.counter = 0
	}
}

func (c *Clock) advanceCounterLocked() {
	if c.counter == math.MaxUint32 {
		c.wall++
		c.counter = 0
		return
	}
	c.counter++
}

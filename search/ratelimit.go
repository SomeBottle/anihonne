package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"net"
	"strings"
	"sync"
	"time"
)

// rateLimiter 是按键隔离的滑动窗口限频器，键只保存加盐后的 IP 哈希
type rateLimiter struct {
	// limit 是单个窗口内允许的最大请求数
	limit int
	// window 是滑动窗口长度
	window time.Duration
	// salt 是每个进程随机生成的不可逆哈希盐
	salt [32]byte
	// mu 保护 buckets 和 lastSweep
	mu sync.Mutex
	// buckets 以 IP 哈希为键保存窗口内的接受时间
	buckets map[[32]byte][]time.Time
	// lastSweep 是上次清理全表过期键的时间
	lastSweep time.Time
}

// newRateLimiter 创建共享滑动窗口限频器
// limit 是每个键在窗口内允许的最大请求数
// window 是窗口时长
func newRateLimiter(limit int, window time.Duration) *rateLimiter {
	limiter := &rateLimiter{limit: limit, window: window, buckets: make(map[[32]byte][]time.Time)}
	if _, err := rand.Read(limiter.salt[:]); err != nil {
		// 密码学随机源不可用几乎只会发生在系统严重异常时，退化为进程内哈希盐仍不保存 IP
		now := time.Now().UnixNano()
		for index := 0; index < len(limiter.salt); index += 8 {
			var block [8]byte
			binary.LittleEndian.PutUint64(block[:], uint64(now)+uint64(index))
			digest := sha256.Sum256(block[:])
			copy(limiter.salt[index:], digest[:min(8, len(limiter.salt)-index)])
		}
	}
	return limiter
}

// allow 尝试为一次请求占用配额并返回是否放行及需要等待的时间
// remoteAddr 是 HTTP 对端地址，可能带端口
// now 是本次判断使用的当前时间，便于测试注入
func (l *rateLimiter) allow(remoteAddr string, now time.Time) (bool, time.Duration) {
	key := l.hashRemote(remoteAddr)
	cutoff := now.Add(-l.window)
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.lastSweep.IsZero() || now.Sub(l.lastSweep) >= l.window {
		for bucketKey, bucket := range l.buckets {
			expired := 0
			for expired < len(bucket) && !bucket[expired].After(cutoff) {
				expired++
			}
			if expired == len(bucket) {
				delete(l.buckets, bucketKey)
			} else if expired > 0 {
				l.buckets[bucketKey] = bucket[expired:]
			}
		}
		l.lastSweep = now
	}

	bucket := l.buckets[key]
	expired := 0
	for expired < len(bucket) && !bucket[expired].After(cutoff) {
		expired++
	}
	if expired > 0 {
		bucket = bucket[expired:]
	}
	if len(bucket) >= l.limit {
		retryAfter := bucket[0].Add(l.window).Sub(now)
		if retryAfter < 0 {
			retryAfter = 0
		}
		l.buckets[key] = bucket
		return false, retryAfter
	}
	bucket = append(bucket, now)
	l.buckets[key] = bucket
	return true, 0
}

// hashRemote 把对端地址中的 IP 规范化后与进程盐拼在一起做 SHA-256
// remoteAddr 是形如 1.2.3.4:1234 或 [::1]:1234 的地址
func (l *rateLimiter) hashRemote(remoteAddr string) [32]byte {
	host := strings.TrimSpace(remoteAddr)
	if parsedHost, _, err := net.SplitHostPort(host); err == nil {
		host = parsedHost
	}
	host = strings.Trim(host, "[]")
	if ip := net.ParseIP(host); ip != nil {
		host = ip.String()
	}
	digest := sha256.New()
	_, _ = digest.Write(l.salt[:])
	_, _ = digest.Write([]byte(host))
	var result [32]byte
	copy(result[:], digest.Sum(nil))
	return result
}

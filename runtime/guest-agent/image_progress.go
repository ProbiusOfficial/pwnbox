package main

import (
	"fmt"
	"io"
	"log"
	"strings"
	"sync"
	"time"
)

const (
	// 只对较大的 blob（镜像层）输出传输进度，避免 manifest/config 小文件刷屏。
	imageProgressMinBlobBytes = 256 * 1024
	imageProgressLogInterval  = 3 * time.Second
	imageProgressLogPercent   = 10
)

// imageTransferStats 汇总一次镜像导入中经 9p 传输的层/blob 规模，供结束日志输出。
type imageTransferStats struct {
	mu           sync.Mutex
	blobs        int
	totalBytes   int64
	startedAt    time.Time
	lastActivity time.Time
}

func newImageTransferStats() *imageTransferStats {
	now := time.Now()
	return &imageTransferStats{startedAt: now, lastActivity: now}
}

func (s *imageTransferStats) addBlob(size int64) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.blobs++
	s.totalBytes += size
	s.lastActivity = time.Now()
	s.mu.Unlock()
}

func (s *imageTransferStats) snapshot() (blobs int, totalBytes int64) {
	if s == nil {
		return 0, 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.blobs, s.totalBytes
}

func formatTransferSize(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.2f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

func shortBlobDigest(digest string) string {
	d := strings.TrimPrefix(digest, "sha256:")
	if len(d) > 12 {
		d = d[:12]
	}
	return d
}

// blobProgressReader 包装 9p 镜像 blob 的读取过程，按 10% 或 3s 限频输出传输进度，
// 让启动面板在镜像导入期间能看到“读了多少 / 总共多少 / 百分比”。
type blobProgressReader struct {
	rc       io.ReadCloser
	digest   string
	total    int64
	read     int64
	started  time.Time
	lastLog  time.Time
	lastPct  int
	finished bool
}

func newBlobProgressReader(rc io.ReadCloser, digest string, size int64, stats *imageTransferStats) io.ReadCloser {
	if size < imageProgressMinBlobBytes {
		return rc
	}
	now := time.Now()
	p := &blobProgressReader{
		rc:      rc,
		digest:  shortBlobDigest(digest),
		total:   size,
		started: now,
		lastLog: now,
	}
	stats.addBlob(size)
	log.Printf("[image] 开始读取镜像层 sha256:%s（%s）", p.digest, formatTransferSize(size))
	return p
}

func (p *blobProgressReader) Read(buf []byte) (int, error) {
	n, err := p.rc.Read(buf)
	if n > 0 {
		p.read += int64(n)
		p.report(false)
	}
	if err == io.EOF {
		p.report(true)
	}
	return n, err
}

func (p *blobProgressReader) report(force bool) {
	if p.finished || p.total <= 0 {
		return
	}
	if p.read >= p.total {
		p.finished = true
		p.lastLog = time.Now()
		log.Printf("[image] 镜像层 sha256:%s 读取完成：%s（耗时 %.1fs）",
			p.digest, formatTransferSize(p.read), time.Since(p.started).Seconds())
		return
	}
	pct := int(p.read * 100 / p.total)
	if pct <= p.lastPct {
		return
	}
	now := time.Now()
	if pct < p.lastPct+imageProgressLogPercent && now.Sub(p.lastLog) < imageProgressLogInterval && !force {
		return
	}
	p.lastPct = pct
	p.lastLog = now
	log.Printf("[image] 镜像层 sha256:%s：%s / %s（%d%%）",
		p.digest, formatTransferSize(p.read), formatTransferSize(p.total), pct)
}

func (p *blobProgressReader) Close() error {
	if !p.finished && p.total > 0 && p.read >= imageProgressMinBlobBytes {
		p.finished = true
		log.Printf("[image] 镜像层 sha256:%s 读取中止：%s / %s（耗时 %.1fs）",
			p.digest, formatTransferSize(p.read), formatTransferSize(p.total), time.Since(p.started).Seconds())
	}
	return p.rc.Close()
}

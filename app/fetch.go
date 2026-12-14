// 通用资产下载与解压：首装组件和增量更新共用一套。
//
// 设计要点：
//   - 断点续传：546MB 的镜像从 GitHub 拉一半断掉，不能从头再来，落 .part 文件续
//   - 多源回退：主源超时/404 自动换镜像（PWNBOX_UPDATE_MIRROR，逗号分隔的 base URL）
//   - 校验不过就丢弃重下：拼接错位的 .part 不能留到下一轮
//   - 离线模式：PWNBOX_OFFLINE=1 时直接报错，不发出任何网络请求
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	fetchBuffer    = 4 << 20 // 4MB 读写块
	fetchTries     = 3
	fetchIdleLimit = 2 * time.Minute // 连续这么久没有新字节就放弃连接

	// 文件校验通常只处理组件清单中的小文件；复用 128 KiB 缓冲即可，
	// 不再为每个文件单独分配 4 MiB。
	fileHashBufferSize = 128 << 10
)

var fileHashBufferPool = sync.Pool{
	New: func() any {
		buf := make([]byte, fileHashBufferSize)
		return &buf
	},
}

// newFetchClient 每次下载现构一个：代理要能跟着设置变，不能钉死在包初始化时。
func newFetchClient() *http.Client {
	tr := newTransport()
	tr.ResponseHeaderTimeout = 30 * time.Second
	tr.TLSHandshakeTimeout = 15 * time.Second
	tr.IdleConnTimeout = 90 * time.Second
	return newHTTPClientWithTransport(tr, 0)
}

// idleReader 记录最后一次收到字节的时间，供看门狗判断连接是否已经停住。
type idleReader struct {
	r    io.Reader
	last *int64
}

func (i *idleReader) Read(p []byte) (int, error) {
	n, err := i.r.Read(p)
	if n > 0 {
		atomic.StoreInt64(i.last, time.Now().UnixNano())
	}
	return n, err
}

var errOffline = errors.New("离线模式：不联网下载组件")

func offlineMode() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("PWNBOX_OFFLINE"))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

func fetchUA() string {
	return "pwnbox/" + appVersion
}

// assetURLs 返回候选地址：manifest 同目录优先，镜像依次兜底。
func assetURLs(asset string) []string {
	urls := []string{updateAssetURL(asset)}
	for _, m := range strings.Split(os.Getenv("PWNBOX_UPDATE_MIRROR"), ",") {
		m = strings.TrimSpace(m)
		if m == "" {
			continue
		}
		urls = append(urls, strings.TrimRight(m, "/")+"/"+asset)
	}
	return urls
}

func fileSHASum(path string) (string, error) {
	bufp := fileHashBufferPool.Get().(*[]byte)
	defer fileHashBufferPool.Put(bufp)
	return fileSHASumWithBuffer(path, *bufp)
}

func fileSHASumWithBuffer(path string, buf []byte) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	if len(buf) == 0 {
		return "", errors.New("SHA256 缓冲为空")
	}
	h := sha256.New()
	// 隐藏 *os.File 的 WriterTo，让 CopyBuffer 确实使用 pool 中的小缓冲。
	if _, err := io.CopyBuffer(h, struct{ io.Reader }{f}, buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// progressWriter 把写入量折算成百分比回调；Content-Length 未知时不报进度。
type progressWriter struct {
	dst   io.Writer
	read  int64
	total int64
	last  int
	fn    func(pct int, read, total int64)
}

func (p *progressWriter) Write(b []byte) (int, error) {
	n, err := p.dst.Write(b)
	p.read += int64(n)
	if p.total > 0 && p.fn != nil {
		pct := int(p.read * 100 / p.total)
		if pct > 100 {
			pct = 100
		}
		if pct != p.last {
			p.last = pct
			p.fn(pct, p.read, p.total)
		}
	}
	return n, err
}

// fetchAsset 下载 asset 到 dst，并校验 sha256。失败会依次尝试镜像。
func fetchAsset(asset, dst, wantSHA string, wantSize int64, onProgress progressFunc) error {
	if offlineMode() {
		return errOffline
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	var lastErr error
	for _, url := range assetURLs(asset) {
		if err := downloadResume(url, dst, wantSize, onProgress); err != nil {
			lastErr = err
			continue
		}
		got, err := fileSHASum(dst)
		if err == nil && strings.EqualFold(got, wantSHA) {
			return nil
		}
		// 校验不过：可能是续传拼错了，整份丢弃，换下一个源
		_ = os.Remove(dst)
		_ = os.Remove(dst + ".part")
		lastErr = fmt.Errorf("%s 校验失败（期望 %s…，实得 %s…）", asset, short(wantSHA), short(got))
	}
	if lastErr == nil {
		lastErr = errors.New("没有可用的下载源")
	}
	return lastErr
}

func short(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}

type progressFunc func(pct int, read, total int64)

// downloadResume 在 .part 上续写，成功后改名成正式文件。
func downloadResume(url, dst string, expectSize int64, onProgress progressFunc) error {
	part := dst + ".part"
	var lastErr error
	for attempt := 0; attempt < fetchTries; attempt++ {
		lastErr = downloadOnce(url, part, expectSize, onProgress)
		if lastErr == nil {
			return os.Rename(part, dst)
		}
		if offlineMode() {
			break
		}
		time.Sleep(time.Duration(attempt+1) * 700 * time.Millisecond)
	}
	return lastErr
}

func downloadOnce(url, part string, expectSize int64, onProgress progressFunc) error {
	var offset int64
	if st, err := os.Stat(part); err == nil {
		offset = st.Size()
	}
	if expectSize > 0 {
		if offset == expectSize {
			return nil // 上次其实已经下完，只是没改名
		}
		if offset > expectSize {
			offset = 0
			_ = os.Remove(part)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", fetchUA())
	if offset > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
	}

	// 空闲超时看门狗：连续 fetchIdleLimit 无新数据时取消请求，避免低速连接长时间挂起
	var lastRead int64
	atomic.StoreInt64(&lastRead, time.Now().UnixNano())
	stopWatch := make(chan struct{})
	defer close(stopWatch)
	go func() {
		t := time.NewTicker(5 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-stopWatch:
				return
			case <-t.C:
				if time.Since(time.Unix(0, atomic.LoadInt64(&lastRead))) > fetchIdleLimit {
					cancel()
					return
				}
			}
		}
	}()

	resp, err := newFetchClient().Do(req)
	if err != nil {
		return fmt.Errorf("连接下载源失败：%s", redactProxyText(err.Error()))
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusPartialContent:
		// 续传成功，offset 有效
	case http.StatusOK:
		offset = 0 // 服务器忽略 Range，从头写
	case http.StatusRequestedRangeNotSatisfiable:
		_ = os.Remove(part)
		return fmt.Errorf("服务端拒绝续传，已清空重试")
	default:
		return fmt.Errorf("下载返回 %d", resp.StatusCode)
	}

	flag := os.O_CREATE | os.O_WRONLY
	if offset > 0 {
		flag |= os.O_APPEND
	} else {
		flag |= os.O_TRUNC
	}
	f, err := os.OpenFile(part, flag, 0o644)
	if err != nil {
		return err
	}

	total := expectSize
	if total <= 0 {
		total = resp.ContentLength + offset
	}
	pw := &progressWriter{dst: f, read: offset, total: total, last: -1}
	pw.fn = onProgress
	// 先把已有的 offset 报一次，续传时进度条不会从 0 跳
	if onProgress != nil && total > 0 && offset > 0 {
		onProgress(int(offset*100/total), offset, total)
	}

	_, cerr := io.CopyBuffer(pw, &idleReader{r: resp.Body, last: &lastRead}, make([]byte, fetchBuffer))
	if cerr != nil {
		_ = f.Close() // 保留 .part，下一轮接着下
		return fmt.Errorf("传输中断：%w", cerr)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if expectSize > 0 {
		if st, err := os.Stat(part); err == nil && st.Size() != expectSize {
			return fmt.Errorf("大小不符（期望 %d，实得 %d）", expectSize, st.Size())
		}
	}
	return nil
}

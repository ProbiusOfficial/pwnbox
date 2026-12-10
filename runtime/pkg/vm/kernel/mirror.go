package kernel

import (
	"context"
	"fmt"
	"net/http"
	"time"
)

// Mirror 镜像站
type Mirror struct {
	Name string
	URL  string // 不含尾部 /
}

// DefaultMirrors 默认镜像站列表（按优先级排序）
var DefaultMirrors = []Mirror{
	{Name: "tuna", URL: "https://mirrors.tuna.tsinghua.edu.cn/alpine"},
	{Name: "ustc", URL: "https://mirrors.ustc.edu.cn/alpine"},
	{Name: "aliyun", URL: "https://mirrors.aliyun.com/alpine"},
	{Name: "official", URL: "https://dl-cdn.alpinelinux.org/alpine"},
}

func PreferMirror(mirrors []Mirror, preferred Mirror) []Mirror {
	if preferred.URL == "" {
		return mirrors
	}
	result := []Mirror{preferred}
	for _, m := range mirrors {
		if m.URL != preferred.URL {
			result = append(result, m)
		}
	}
	return result
}

// SelectFastestMirror 探测并选择最快的镜像站
func SelectFastestMirror(ctx context.Context, mirrors []Mirror) Mirror {
	if len(mirrors) == 0 {
		return DefaultMirrors[0]
	}

	type result struct {
		mirror  Mirror
		latency time.Duration
		err     error
	}

	ch := make(chan result, len(mirrors))

	for _, m := range mirrors {
		go func(m Mirror) {
			start := time.Now()
			// 用 HEAD 请求探测，超时 5 秒
			reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()

			req, err := http.NewRequestWithContext(reqCtx, "HEAD", m.URL+"/latest-stable/main/", nil)
			if err != nil {
				ch <- result{m, 0, err}
				return
			}

			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				ch <- result{m, 0, err}
				return
			}
			resp.Body.Close()

			if resp.StatusCode != http.StatusOK {
				ch <- result{m, 0, fmt.Errorf("HTTP %d", resp.StatusCode)}
				return
			}

			ch <- result{m, time.Since(start), nil}
		}(m)
	}

	var best *result
	for range mirrors {
		r := <-ch
		if r.err != nil {
			continue
		}
		if best == nil || r.latency < best.latency {
			best = &r
		}
	}

	if best == nil {
		return mirrors[0] // 全部失败，用第一个
	}
	return best.mirror
}

// TryMirrors 依次尝试镜像站执行操作，直到成功
func TryMirrors(ctx context.Context, mirrors []Mirror, fn func(mirrorURL string) error) (usedMirror Mirror, err error) {
	for _, m := range mirrors {
		if err = fn(m.URL); err == nil {
			return m, nil
		}
		// 继续尝试下一个
	}
	return Mirror{}, fmt.Errorf("all mirrors failed, last error: %w", err)
}

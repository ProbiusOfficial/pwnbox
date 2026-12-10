// bsdiff/bspatch 的最小应用实现。
//
// 补丁由发布端的 scripts/make-update.py（bsdiff4）生成，格式就是经典 BSDIFF40；
// 这里只做 apply，压缩块用标准库 compress/bzip2 解，所以不引入任何第三方依赖。
//
// 适用场景：一个 13 MB 的 Go 二进制，改动几行前端后整体变 13 MB，
// 但 bsdiff 出来的补丁通常只有 1~3 MB —— 增量更新省的就是这部分。
package main

import (
	"bytes"
	"compress/bzip2"
	"errors"
	"fmt"
	"io"
)

const bsdiffMagic = "BSDIFF40"

// offtin 读 bsdiff 的 int64：小端，但最高位是符号位（"sign-magnitude"）。
func offtin(b []byte) int64 {
	y := int64(b[7] & 0x7f)
	for i := 6; i >= 0; i-- {
		y = y*256 + int64(b[i])
	}
	if b[7]&0x80 != 0 {
		return -y
	}
	return y
}

// applyBSDiff 用 old 和 patch 还原出新文件内容。
func applyBSDiff(old, patch []byte) ([]byte, error) {
	if len(patch) < 32 {
		return nil, errors.New("补丁文件过短")
	}
	if string(patch[:8]) != bsdiffMagic {
		return nil, errors.New("补丁格式不是 BSDIFF40")
	}

	ctrlLen := offtin(patch[8:16])
	diffLen := offtin(patch[16:24])
	newSize := offtin(patch[24:32])
	if ctrlLen < 0 || diffLen < 0 || newSize < 0 {
		return nil, errors.New("补丁头损坏")
	}
	// 一律做减法比较：加法在极端值下会溢出成负数，从而绕过检查
	if ctrlLen > int64(len(patch))-32 {
		return nil, errors.New("补丁文件被截断（控制块）")
	}
	if diffLen > int64(len(patch))-32-ctrlLen {
		return nil, errors.New("补丁文件被截断（差异块）")
	}
	// 防御：正常增量补丁不会把目标文件放大到旧文件的 8 倍以上
	if maxNew := int64(len(old))*8 + 64<<20; newSize > maxNew {
		return nil, fmt.Errorf("补丁声明的新文件过大：%d", newSize)
	}

	ctrl := bzip2.NewReader(bytes.NewReader(patch[32 : 32+ctrlLen]))
	diff := bzip2.NewReader(bytes.NewReader(patch[32+ctrlLen : 32+ctrlLen+diffLen]))
	extra := bzip2.NewReader(bytes.NewReader(patch[32+ctrlLen+diffLen:]))

	out := make([]byte, newSize)
	var oldPos, newPos int64
	var triple [24]byte

	for newPos < newSize {
		if _, err := io.ReadFull(ctrl, triple[:]); err != nil {
			return nil, fmt.Errorf("读取控制块失败：%w", err)
		}
		// bsdiff4 的三元组顺序是 (diff 长度, extra 长度, 源位置跳转)。
		// 注意这不是经典 bspatch 的 (add, seek, extra) ——按经典顺序读会得到负的 extra 长度。
		add := offtin(triple[0:8])
		extraLen := offtin(triple[8:16])
		seek := offtin(triple[16:24])
		if add < 0 || extraLen < 0 {
			return nil, errors.New("补丁控制块含负数长度")
		}
		// 减法比较，避免 newPos+add+extraLen 溢出后变负绕过检查
		if add > newSize-newPos {
			return nil, errors.New("补丁差异块越界")
		}
		if extraLen > newSize-newPos-add {
			return nil, errors.New("补丁新增块越界")
		}

		if add > 0 {
			buf := make([]byte, add)
			if _, err := io.ReadFull(diff, buf); err != nil {
				return nil, fmt.Errorf("读取差异块失败：%w", err)
			}
			for i := int64(0); i < add; i++ {
				if p := oldPos + i; p >= 0 && p < int64(len(old)) {
					out[newPos+i] = old[p] + buf[i]
				} else {
					out[newPos+i] = buf[i]
				}
			}
		}
		newPos += add
		oldPos += add

		if extraLen > 0 {
			if _, err := io.ReadFull(extra, out[newPos:newPos+extraLen]); err != nil {
				return nil, fmt.Errorf("读取新增块失败：%w", err)
			}
			newPos += extraLen
		}
		oldPos += seek
	}
	return out, nil
}

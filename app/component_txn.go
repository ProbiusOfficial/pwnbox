package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

type componentZipCheck struct {
	missing    []string
	mismatched []string
}

// stageComponentZip 在独立目录中解开并校验组件，校验通过后才替换目标顶层路径。
// staging 与目标位于同一父目录，提交阶段的 rename 在 Windows 上也能保持原子性。
func (a *App) stageComponentZip(comp *ManifestComponent, zipPath, base, tag string, startPct, spanPct int, allowMismatch bool) (check componentZipCheck, err error) {
	if comp == nil {
		return check, fmt.Errorf("组件清单为空")
	}
	if err := validateManifestComponentPaths(comp); err != nil {
		return check, err
	}
	if strings.TrimSpace(base) == "" {
		return check, fmt.Errorf("无法定位组件目录")
	}
	base = filepath.Clean(base)
	parent := filepath.Dir(base)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return check, err
	}
	staging, err := os.MkdirTemp(parent, ".pwnbox-component-stage-*")
	if err != nil {
		return check, err
	}
	defer os.RemoveAll(staging)

	if err := a.unzipInto(zipPath, staging, tag, startPct, spanPct); err != nil {
		return check, err
	}
	check = verifyComponentFilesAt(comp, staging)
	if len(check.missing) > 0 {
		return check, fmt.Errorf("组件包缺少以下文件：%s", strings.Join(shortList(check.missing), "、"))
	}
	if len(check.mismatched) > 0 && !allowMismatch {
		return check, fmt.Errorf("%s 校验失败", check.mismatched[0])
	}
	if err := commitStagedComponentRoots(staging, base); err != nil {
		return check, err
	}
	return check, nil
}

func verifyComponentFilesAt(comp *ManifestComponent, base string) (check componentZipCheck) {
	if comp == nil {
		check.missing = append(check.missing, "组件清单为空")
		return check
	}
	bufp := fileHashBufferPool.Get().(*[]byte)
	defer fileHashBufferPool.Put(bufp)
	for _, file := range comp.Files {
		p := safeJoin(base, file.Path)
		if p == "" {
			check.missing = append(check.missing, file.Path)
			continue
		}
		got, err := fileSHASumWithBuffer(p, *bufp)
		if err != nil {
			check.missing = append(check.missing, file.Path)
			continue
		}
		if !strings.EqualFold(got, file.Sha256) {
			check.mismatched = append(check.mismatched, file.Path)
		}
	}
	return check
}

type pathBackup struct {
	destination string
	backup      string
	existed     bool
}

type pathTransaction struct {
	backups []pathBackup
}

func (t *pathTransaction) backupPath(destination string) error {
	destination = filepath.Clean(destination)
	if err := os.MkdirAll(filepath.Dir(destination), 0o755); err != nil {
		return err
	}
	entry := pathBackup{destination: destination}
	if _, err := os.Lstat(destination); err == nil {
		tmp, err := os.CreateTemp(filepath.Dir(destination), ".pwnbox-rollback-*")
		if err != nil {
			return err
		}
		entry.backup = tmp.Name()
		if err := tmp.Close(); err != nil {
			_ = os.Remove(entry.backup)
			return err
		}
		if err := os.Remove(entry.backup); err != nil {
			return err
		}
		if err := os.Rename(destination, entry.backup); err != nil {
			return err
		}
		entry.existed = true
	} else if !os.IsNotExist(err) {
		return err
	}
	t.backups = append(t.backups, entry)
	return nil
}

func (t *pathTransaction) rollback() error {
	var firstErr error
	for i := len(t.backups) - 1; i >= 0; i-- {
		entry := t.backups[i]
		if err := os.RemoveAll(entry.destination); err != nil && firstErr == nil {
			firstErr = err
		}
		if entry.existed {
			if err := os.MkdirAll(filepath.Dir(entry.destination), 0o755); err != nil {
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			if err := os.Rename(entry.backup, entry.destination); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

func (t *pathTransaction) commit() {
	for _, entry := range t.backups {
		if entry.backup != "" {
			_ = os.RemoveAll(entry.backup)
		}
	}
}

func commitStagedComponentRoots(staging, base string) (err error) {
	tx := &pathTransaction{}
	committed := false
	defer func() {
		if committed {
			return
		}
		if restoreErr := tx.rollback(); restoreErr != nil {
			if err == nil {
				err = fmt.Errorf("提交失败，回滚失败：%w", restoreErr)
			} else {
				err = fmt.Errorf("%v；回滚失败：%w", err, restoreErr)
			}
		}
	}()
	entries, err := os.ReadDir(staging)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(base, 0o755); err != nil {
		return err
	}

	for _, entry := range entries {
		name := entry.Name()
		if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\\`) {
			return fmt.Errorf("组件暂存区顶层路径非法：%s", name)
		}
		src := filepath.Join(staging, name)
		dst := filepath.Join(base, name)
		if err := ensureResolvedPathWithin(base, dst); err != nil {
			return err
		}
		if err := tx.backupPath(dst); err != nil {
			return fmt.Errorf("备份 %s 失败：%w", name, err)
		}
		if err := moveStagedPath(src, dst, entry); err != nil {
			return fmt.Errorf("写入 %s 失败：%w", name, err)
		}
	}
	tx.commit()
	committed = true
	return nil
}

func moveStagedPath(src, dst string, entry os.DirEntry) error {
	if err := os.Rename(src, dst); err == nil {
		return nil
	}
	if entry.IsDir() {
		if err := copyTree(src, dst); err != nil {
			return err
		}
		return os.RemoveAll(src)
	}
	info, err := entry.Info()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return nil
	}
	if err := copyFile(src, dst, info.Mode().Perm()); err != nil {
		return err
	}
	return os.Remove(src)
}

func replaceFileTransactional(src, dst string, mode os.FileMode, after func() error) error {
	return replaceFileTransactionalWithCopy(src, dst, mode, true, after)
}

func copyFileTransactional(src, dst string, mode os.FileMode, after func() error) error {
	return replaceFileTransactionalWithCopy(src, dst, mode, false, after)
}

func replaceFileTransactionalWithCopy(src, dst string, mode os.FileMode, move bool, after func() error) (err error) {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	tx := &pathTransaction{}
	if err := tx.backupPath(dst); err != nil {
		return err
	}
	committed := false
	defer func() {
		if committed {
			return
		}
		if restoreErr := tx.rollback(); restoreErr != nil {
			if err == nil {
				err = fmt.Errorf("写入失败，回滚失败：%w", restoreErr)
			} else {
				err = fmt.Errorf("%v；回滚失败：%w", err, restoreErr)
			}
		}
	}()
	if move {
		err = moveFile(src, dst)
	} else {
		err = copyFile(src, dst, mode)
	}
	if err != nil {
		return err
	}
	if mode != 0 {
		if err := os.Chmod(dst, mode); err != nil {
			return err
		}
	}
	if after != nil {
		if err := after(); err != nil {
			return err
		}
	}
	tx.commit()
	committed = true
	return nil
}

package camoufoxnative

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gofrs/flock"
)

const (
	profilePrefix   = "aistudio2api-camoufox-"
	profileLockName = ".aistudio2api-profile.lock"
)

// createProfile 创建单次登录专用的隔离临时 profile 目录，并通过 flock 在生命周期内持有独占锁
func createProfile() (string, *flock.Flock, error) {
	profile, err := os.MkdirTemp("", profilePrefix+"*")
	if err != nil {
		return "", nil, fmt.Errorf("创建 Camoufox 隔离 profile: %w", err)
	}
	lock := flock.New(filepath.Join(profile, profileLockName))
	locked, err := lock.TryLock()
	if err != nil || !locked {
		_ = os.RemoveAll(profile)
		return "", nil, errors.Join(errors.New("锁定 Camoufox 隔离 profile 失败"), err)
	}
	return profile, lock, nil
}

// removeProfile 释放 profile 锁并删除临时目录，文件短暂占用时在 2 秒内重试
func removeProfile(profile string, lock *flock.Flock) error {
	if lock != nil {
		if err := lock.Unlock(); err != nil {
			return fmt.Errorf("释放 Camoufox profile 锁: %w", err)
		}
	}
	if strings.TrimSpace(profile) == "" {
		return nil
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		err := os.RemoveAll(profile)
		if err == nil || errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if time.Now().After(deadline) {
			return err
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// CleanupStaleProfiles 清理历史进程异常退出遗留且已释放锁的临时 Camoufox profile 目录
func CleanupStaleProfiles() (int, error) {
	root := os.TempDir()
	entries, err := os.ReadDir(root)
	if err != nil {
		return 0, fmt.Errorf("读取临时目录: %w", err)
	}
	removed := 0
	var errs []error
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), profilePrefix) {
			continue
		}
		profile := filepath.Join(root, entry.Name())
		lockPath := filepath.Join(profile, profileLockName)
		if _, statErr := os.Stat(lockPath); statErr != nil {
			continue
		}
		lock := flock.New(lockPath)
		locked, lockErr := lock.TryLock()
		if lockErr != nil || !locked {
			continue
		}
		if removeErr := removeProfile(profile, lock); removeErr != nil {
			errs = append(errs, fmt.Errorf("删除遗留 Camoufox profile %s: %w", profile, removeErr))
			continue
		}
		removed++
	}
	return removed, errors.Join(errs...)
}

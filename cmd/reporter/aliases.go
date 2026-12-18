package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/richard-whittemore/TrendInvesting/cmd/internal/alertalias"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// alias returns only a durable phone key (manual "Repeated until you
// acknowledge it"). A storage fault must not silence the warning.
func (n notificationSettings) alias(key string) string {
	if n.state == "" {
		return report.Redacted
	}
	alias, err := storedAlias(n.state, key, rand.Reader)
	if err != nil {
		if n.warn != nil {
			_, _ = fmt.Fprintf(n.warn, "reporter: alert key redacted: %v\n", err)
		}
		return report.Redacted
	}
	return alias
}

// storedAlias serialises concurrent firings across the read and replacement
// (ADR 0028, manual "Acknowledging an alert"). A previous rename may have
// succeeded before a failed directory sync, so confirm durability on reuse.
func storedAlias(state, key string, random io.Reader) (string, error) {
	if !alertalias.ValidKey(key) {
		return "", errors.New("invalid local alert key")
	}
	lock, err := lockAliases(state)
	if err != nil {
		return "", err
	}
	defer func() { _ = lock.Close() }()
	aliases, err := alertalias.Load(state)
	if err != nil {
		return "", err
	}
	if alias := aliases[key]; alias != "" {
		return alias, syncDirectory(filepath.Dir(alertalias.Path(state)))
	}
	var token [16]byte
	if _, err := io.ReadFull(random, token[:]); err != nil {
		return "", err
	}
	alias := alertalias.Prefix + hex.EncodeToString(token[:])
	for _, existing := range aliases {
		if alias == existing {
			return "", errors.New("duplicate alert alias")
		}
	}
	aliases[key] = alias
	return alias, saveAliases(state, aliases)
}

// lockAliases serialises replacements without waiting for another firing
// (ADR 0019, "Alerting"). The caller must close the lock after the sync.
func lockAliases(state string) (*os.File, error) {
	lock, err := os.OpenFile(alertalias.Path(state)+".lock", os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o600)
	if err != nil {
		return nil, err
	}
	info, err := lock.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = errors.New("alert alias lock is not a regular file")
	}
	if err == nil {
		err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	}
	if err != nil {
		_ = lock.Close()
		return nil, err
	}
	return lock, nil
}

// pruneAliases drops mappings with no delivery left after the firing's final
// successful save (manual "The reporter's memory"). Keys can contain pipes.
func pruneAliases(state string, seen map[string]bool) error {
	if _, err := os.Lstat(alertalias.Path(state)); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	lock, err := lockAliases(state)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	aliases, err := alertalias.Load(state)
	if err != nil {
		return err
	}
	kept := make(map[string]string)
	for record := range seen {
		_, key, ok := strings.Cut(record, "|")
		if ok && aliases[key] != "" {
			kept[key] = aliases[key]
		}
	}
	if len(kept) == len(aliases) {
		return nil
	}
	return saveAliases(state, kept)
}

// saveAliases publishes only a mapping both commands can read back
// (manual "Acknowledging an alert"). The caller holds the alias lock.
func saveAliases(state string, aliases map[string]string) error {
	raw, err := json.Marshal(aliases)
	if err != nil {
		return err
	}
	if len(raw) > alertalias.MaxBytes {
		return errors.New("alert alias file would exceed size limit")
	}
	// ti-operator reads through the reporter's group (manual "Acknowledging an alert").
	return writeAtomicMode(alertalias.Path(state), raw, alertalias.Mode)
}

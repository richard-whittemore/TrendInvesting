package main

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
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
	lock, err := lockFile(alertalias.Path(state) + ".lock")
	if err != nil {
		return "", err
	}
	defer func() { _ = lock.Close() }()
	aliases, err := alertalias.Load(state)
	if err != nil {
		return "", err
	}
	if binding := aliases[key]; binding != "" {
		return binding.Alias(), syncDirectory(filepath.Dir(alertalias.Path(state)))
	}
	var nonce [16]byte
	if _, err := io.ReadFull(random, nonce[:]); err != nil {
		return "", err
	}
	binding := alertalias.Bind(key, nonce)
	for _, existing := range aliases {
		if binding.Alias() == existing.Alias() {
			return "", errors.New("duplicate alert alias")
		}
	}
	aliases[key] = binding
	return binding.Alias(), saveAliases(state, aliases)
}

// lockFile serialises firings or file replacements without waiting
// (ADR 0019, "Alerting"). The caller must close the lock after the sync.
func lockFile(path string) (*os.File, error) {
	lock, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o600)
	if err != nil {
		return nil, err
	}
	info, err := lock.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = errors.New("lock is not a regular file")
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

// pruneAliases keeps only incidents still awaiting acknowledgement in
// the verified journal (manual "The reporter's memory"). Hold the firing
// lock from before loading state through this replacement.
func pruneAliases(state string, alerts []report.Alert) error {
	if _, err := os.Lstat(alertalias.Path(state)); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	lock, err := lockFile(alertalias.Path(state) + ".lock")
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	aliases, err := alertalias.Load(state)
	if err != nil {
		return err
	}
	kept := make(map[string]alertalias.Binding)
	for _, a := range alerts {
		if a.Repeat && a.Attention() == report.ActionNeeded && !a.Acknowledged && !a.Ended && aliases[a.Key] != "" {
			kept[a.Key] = aliases[a.Key]
		}
	}
	if len(kept) == len(aliases) {
		return nil
	}
	return saveAliases(state, kept)
}

// saveAliases publishes only a mapping both commands can read back
// (manual "Acknowledging an alert"). The caller holds the alias lock.
func saveAliases(state string, aliases map[string]alertalias.Binding) error {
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

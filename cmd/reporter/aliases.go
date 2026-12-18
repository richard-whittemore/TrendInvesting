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
	path := alertalias.Path(state)
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return "", err
	}
	defer func() { _ = lock.Close() }()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return "", err
	}
	aliases, err := alertalias.Load(state)
	if err != nil {
		return "", err
	}
	if alias := aliases[key]; alias != "" {
		return alias, syncDirectory(filepath.Dir(path))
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
	raw, err := json.Marshal(aliases)
	if err != nil {
		return "", err
	}
	// ti-operator reads through the reporter's group (manual "Acknowledging an alert").
	return alias, writeAtomicMode(path, raw, 0o640)
}

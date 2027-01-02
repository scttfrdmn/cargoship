package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/config"
)

// uploadHistoryStore returns the per-upload outcome history (#261):
// CARGOSHIP_UPLOAD_HISTORY when set, else the config file's
// cost_control.upload_history_location, else none (the history is opt-in).
// The key used to be documented and never read (#1464). Its path is absolute
// or ~/path: the commands that use it run in any directory, so a relative path
// would name a different file in each.
func uploadHistoryStore() (*cost.UploadHistoryStore, error) {
	if os.Getenv(cost.UploadHistoryEnv) != "" {
		return cost.NewUploadHistoryStore(""), nil
	}
	loc, err := uploadHistoryLocation(userSettings())
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUsage, err)
	}
	return cost.NewUploadHistoryStore(loc), nil
}

// uploadHistoryLocation is the config file s's
// cost_control.upload_history_location as uploadHistoryStore uses it: "",
// "1" or "true", or an absolute path, a ~/path expanded. Any other path is
// relative, and an error (config --validate reports it too, #2618).
func uploadHistoryLocation(s *config.FileSettings) (string, error) {
	loc := s.UploadHistory
	switch {
	case loc == "", loc == "1", loc == "true", filepath.IsAbs(loc):
	case strings.HasPrefix(filepath.ToSlash(loc), "~/"):
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("cost_control.upload_history_location in %s: expand %q: %w", s.Path, loc, err)
		}
		loc = filepath.Join(home, filepath.FromSlash(loc[2:]))
	default:
		return "", fmt.Errorf("cost_control.upload_history_location in %s: %q is a relative path; use an absolute path, ~/path, or true for the default file",
			s.Path, loc)
	}
	return loc, nil
}

// userSettings returns what the config file in use sets that CargoShip reads
// (#989): the file ResolveConfigFile finds, the one initConfig reported. A
// missing or unreadable file gives empty settings; initConfig has said why.
func userSettings() *config.FileSettings {
	s, err := config.LoadFileSettings(cfgFile)
	if err != nil || s == nil {
		return &config.FileSettings{}
	}
	return s
}

// requireEncryption enforces the config file's security.require_encryption
// (#989) for command, which will encrypt its data under kmsKeyID ("" = none).
// The key used to be validated and then read by nothing, so a user who set it
// got no enforcement at all.
func requireEncryption(s *config.FileSettings, kmsKeyID, command string) error {
	if !s.RequireEncryption {
		return nil
	}
	if msg := encryptionConflict(s); msg != "" {
		return fmt.Errorf("%w: %s", ErrUsage, msg)
	}
	if kmsKeyID != "" {
		return nil
	}
	// sync has its own --kms-key-id since #990, so one message fits both.
	return fmt.Errorf("%w: %s sets security.require_encryption, so %s needs a KMS key: pass --kms-key-id or set storage.kms_key_id",
		ErrUsage, s.Path, command)
}

// encryptionConflict says why requireEncryption refuses a config file, s,
// that sets security.require_encryption and also storage.sse_encryption:
// false, or is "" (config --validate reports it too, #2318 review).
func encryptionConflict(s *config.FileSettings) string {
	if !s.RequireEncryption || !s.SSEDisabled {
		return ""
	}
	return s.Path + " sets security.require_encryption and also storage.sse_encryption: false; remove one of them"
}

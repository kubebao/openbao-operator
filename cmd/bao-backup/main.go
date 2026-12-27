package main

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/kubebao/openbao-operator/internal/platform/constants"
)

const (
	// Exit codes
	exitSuccess           = 0
	exitConfigError       = 1
	exitAuthError         = 2
	exitLeaderDiscovery   = 3
	exitSnapshotError     = 4
	exitStorageError      = 5
	exitVerificationError = 6
)

func main() {
	ctx := context.Background()

	// Check executor mode
	mode := os.Getenv(constants.EnvExecutorMode)
	prefix := "bao-backup"
	var err error

	switch mode {
	case "retention", constants.ExecutorModeRetentionGuarded, constants.ExecutorModeRetentionAzureIdentity:
		err = runRetention(ctx)
	case constants.ExecutorModeRestore, constants.ExecutorModeRestoreGuarded,
		constants.ExecutorModeRestoreReadOnlySource,
		constants.ExecutorModeRestoreAzureIdentity:
		prefix = "bao-restore"
		err = runRestore(ctx)
	case "backup", "", constants.ExecutorModeBackupAzureIdentity:
		// Default to backup mode for backward compatibility
		err = run(ctx)
	case constants.ExecutorModeBackupAzureHTTPS, constants.ExecutorModeRestoreAzureHTTPS,
		constants.ExecutorModeRetentionAzureHTTPS:
		err = errors.New("the Azure Job lacks a storage identity. Use matching controller and executor versions")
	default:
		_, _ = fmt.Fprintf(os.Stderr, "unknown EXECUTOR_MODE: %s\n", mode)
		os.Exit(exitConfigError)
	}

	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "%s error: %v\n", prefix, err)
		os.Exit(exitCodeForError(err))
	}
	os.Exit(exitSuccess)
}

func exitCodeForError(err error) int {
	if err == nil {
		return exitSuccess
	}

	switch {
	case errors.Is(err, errConfigCategory):
		return exitConfigError
	case errors.Is(err, errAuthCategory):
		return exitAuthError
	case errors.Is(err, errLeaderCategory):
		return exitLeaderDiscovery
	case errors.Is(err, errSnapshotCategory):
		return exitSnapshotError
	case errors.Is(err, errStorageCategory):
		return exitStorageError
	case errors.Is(err, errVerificationCategory):
		return exitVerificationError
	default:
		return exitConfigError
	}
}

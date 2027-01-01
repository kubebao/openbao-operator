package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

func runPreflightChecks() error {
	if dir := os.Getenv(portopenbao.EnvAuditDirectory); dir != "" {
		if err := portopenbao.ValidateAuditFileStorageMountPath(dir); err != nil {
			return err
		}
		if err := checkAuditDirectory(dir); err != nil {
			return fmt.Errorf("audit file storage preflight failed in %q: %w", dir, err)
		}
	}
	if !strings.EqualFold(strings.TrimSpace(os.Getenv(portopenbao.EnvBaoSealType)), portopenbao.SealTypePKCS11) {
		return nil
	}
	return validatePKCS11Runtime()
}

// Check the actual Pod subdirectory as the server user before self-init can
// persist partial state. Never open or truncate an existing audit log.
func checkAuditDirectory(dir string) error {
	file, err := os.CreateTemp(dir, ".bao-write-check-*")
	if err != nil {
		return err
	}
	_, writeErr := file.WriteString("audit storage preflight\n")
	return errors.Join(writeErr, file.Close(), os.Remove(file.Name()))
}

func validatePKCS11Runtime() error {
	lib := strings.TrimSpace(os.Getenv(portopenbao.EnvBaoHSMLib))
	if lib == "" {
		return fmt.Errorf(
			"%s is required when %s=%s",
			portopenbao.EnvBaoHSMLib,
			portopenbao.EnvBaoSealType,
			portopenbao.SealTypePKCS11,
		)
	}

	cleanLib := filepath.Clean(lib)
	info, err := os.Stat(cleanLib)
	if err != nil {
		return fmt.Errorf("PKCS#11 library %q is not accessible: %w", lib, err)
	}
	if info.IsDir() {
		return fmt.Errorf("PKCS#11 library %q is a directory, expected a file", lib)
	}
	return nil
}

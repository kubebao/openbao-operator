package main

import (
	"bytes"
	"crypto/sha256"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

func TestAuditDirectoryPreflight(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "audit.jsonl")
	if err := os.WriteFile(logPath, []byte("existing record\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := checkAuditDirectory(dir); err != nil {
		t.Fatal(err)
	}
	if files, err := os.ReadDir(dir); err != nil || len(files) != 1 {
		t.Fatalf("unexpected files after preflight: %v, %v", files, err)
	}
	if data, err := os.ReadFile(logPath); err != nil || string(data) != "existing record\n" {
		t.Fatalf("existing audit log changed: %q, %v", data, err)
	}
	if err := checkAuditDirectory(logPath); err == nil {
		t.Fatal("expected failure when a file occupies the audit directory")
	}
	t.Setenv(portopenbao.EnvAuditDirectory, dir)
	if err := runPreflightChecks(); err == nil {
		t.Fatal("expected rejection outside the audit mount boundary")
	}
}

func TestRunPreflightChecks_PKCS11Library(t *testing.T) {
	t.Run("skips when seal type is not pkcs11", func(t *testing.T) {
		t.Setenv(portopenbao.EnvBaoSealType, "transit")
		t.Setenv(portopenbao.EnvBaoHSMLib, "/missing/pkcs11.so")

		if err := runPreflightChecks(); err != nil {
			t.Fatalf("runPreflightChecks() error = %v, want nil", err)
		}
	})

	t.Run("passes when configured library exists", func(t *testing.T) {
		tmpFile, err := os.CreateTemp(t.TempDir(), "libpkcs11-*.so")
		if err != nil {
			t.Fatalf("failed to create temp library: %v", err)
		}
		if err := tmpFile.Close(); err != nil {
			t.Fatalf("failed to close temp library: %v", err)
		}

		t.Setenv(portopenbao.EnvBaoSealType, portopenbao.SealTypePKCS11)
		t.Setenv(portopenbao.EnvBaoHSMLib, tmpFile.Name())

		if err := runPreflightChecks(); err != nil {
			t.Fatalf("runPreflightChecks() error = %v, want nil", err)
		}
	})

	t.Run("fails clearly when configured library env is missing", func(t *testing.T) {
		t.Setenv(portopenbao.EnvBaoSealType, portopenbao.SealTypePKCS11)

		err := runPreflightChecks()
		if err == nil {
			t.Fatal("runPreflightChecks() error = nil, want missing library env error")
		}
		if !strings.Contains(err.Error(), "BAO_HSM_LIB is required when BAO_SEAL_TYPE=pkcs11") {
			t.Fatalf("error = %v, want clear missing library env message", err)
		}
	})

	t.Run("fails clearly when configured library is missing", func(t *testing.T) {
		t.Setenv(portopenbao.EnvBaoSealType, portopenbao.SealTypePKCS11)
		t.Setenv(portopenbao.EnvBaoHSMLib, "/missing/pkcs11.so")

		err := runPreflightChecks()
		if err == nil {
			t.Fatal("runPreflightChecks() error = nil, want missing library error")
		}
		if !strings.Contains(err.Error(), `PKCS#11 library "/missing/pkcs11.so" is not accessible`) {
			t.Fatalf("error = %v, want clear PKCS#11 library message", err)
		}
	})
}

// Test_getFileHash tests the getFileHash function with various file scenarios.
// This is a unit test focusing on deterministic file hashing logic.
func Test_getFileHash(t *testing.T) {
	tests := []struct {
		name      string
		setupFile func(t *testing.T) string // returns file path
		wantErr   bool
		verify    func(t *testing.T, hash []byte, filePath string) // optional verification function
	}{
		{
			name: "valid file with content",
			setupFile: func(t *testing.T) string {
				t.Helper()

				tmpFile, err := os.CreateTemp("", "test-*.txt")
				if err != nil {
					t.Fatalf("failed to create temp file: %v", err)
				}
				content := []byte("test content")
				if _, err := tmpFile.Write(content); err != nil {
					t.Fatalf("failed to write to temp file: %v", err)
				}
				if err := tmpFile.Close(); err != nil {
					t.Fatalf("failed to close temp file: %v", err)
				}
				return tmpFile.Name()
			},
			wantErr: false,
			verify: func(t *testing.T, hash []byte, filePath string) {
				t.Helper()

				// Verify hash matches expected SHA256
				f, err := os.Open(filePath)
				if err != nil {
					t.Fatalf("failed to open file for verification: %v", err)
				}
				defer func() { _ = f.Close() }()

				h := sha256.New()
				if _, err := io.Copy(h, f); err != nil {
					t.Fatalf("failed to compute hash for verification: %v", err)
				}
				expected := h.Sum(nil)

				if !bytes.Equal(hash, expected) {
					t.Errorf("getFileHash() = %x, want %x", hash, expected)
				}

				// Hash should be 32 bytes (SHA256)
				if len(hash) != 32 {
					t.Errorf("getFileHash() returned hash of length %d, want 32", len(hash))
				}
			},
		},
		{
			name: "non-existent file",
			setupFile: func(t *testing.T) string {
				t.Helper()

				return "/nonexistent/file/path"
			},
			wantErr: true,
		},
		{
			name: "empty file",
			setupFile: func(t *testing.T) string {
				t.Helper()

				tmpFile, err := os.CreateTemp("", "test-empty-*.txt")
				if err != nil {
					t.Fatalf("failed to create temp file: %v", err)
				}
				if err := tmpFile.Close(); err != nil {
					t.Fatalf("failed to close temp file: %v", err)
				}
				return tmpFile.Name()
			},
			wantErr: false,
			verify: func(t *testing.T, hash []byte, filePath string) {
				t.Helper()

				// Empty file should have a known SHA256 hash
				expected := sha256.Sum256([]byte{})
				if !bytes.Equal(hash, expected[:]) {
					t.Errorf("getFileHash() for empty file = %x, want %x", hash, expected[:])
				}
			},
		},
		{
			name: "file with binary content",
			setupFile: func(t *testing.T) string {
				t.Helper()

				tmpFile, err := os.CreateTemp("", "test-binary-*.bin")
				if err != nil {
					t.Fatalf("failed to create temp file: %v", err)
				}
				content := []byte{0x00, 0x01, 0x02, 0xFF, 0xFE, 0xFD}
				if _, err := tmpFile.Write(content); err != nil {
					t.Fatalf("failed to write to temp file: %v", err)
				}
				if err := tmpFile.Close(); err != nil {
					t.Fatalf("failed to close temp file: %v", err)
				}
				return tmpFile.Name()
			},
			wantErr: false,
			verify: func(t *testing.T, hash []byte, filePath string) {
				t.Helper()

				// Verify hash is correct
				f, err := os.Open(filePath)
				if err != nil {
					t.Fatalf("failed to open file for verification: %v", err)
				}
				defer func() { _ = f.Close() }()

				h := sha256.New()
				if _, err := io.Copy(h, f); err != nil {
					t.Fatalf("failed to compute hash for verification: %v", err)
				}
				expected := h.Sum(nil)

				if !bytes.Equal(hash, expected) {
					t.Errorf("getFileHash() = %x, want %x", hash, expected)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			filePath := tt.setupFile(t)
			defer func() {
				if err := os.Remove(filePath); err != nil && !os.IsNotExist(err) {
					t.Logf("failed to cleanup temp file: %v", err)
				}
			}()

			got, err := getFileHash(filePath)
			if (err != nil) != tt.wantErr {
				t.Errorf("getFileHash() error = %v, wantErr %v", err, tt.wantErr)
				return
			}

			if !tt.wantErr && tt.verify != nil {
				tt.verify(t, got, filePath)
			}
		})
	}
}

// Test_getFileHash_Consistency verifies that hashing the same file multiple times
// produces consistent results.
func Test_getFileHash_Consistency(t *testing.T) {
	tmpFile, err := os.CreateTemp("", "test-consistency-*.txt")
	if err != nil {
		t.Fatalf("failed to create temp file: %v", err)
	}
	defer func() { _ = os.Remove(tmpFile.Name()) }()

	content := []byte("consistent content")
	if _, err := tmpFile.Write(content); err != nil {
		t.Fatalf("failed to write to temp file: %v", err)
	}
	if err := tmpFile.Close(); err != nil {
		t.Fatalf("failed to close temp file: %v", err)
	}

	// Get hash multiple times - should be consistent
	hash1, err := getFileHash(tmpFile.Name())
	if err != nil {
		t.Fatalf("getFileHash() failed: %v", err)
	}

	hash2, err := getFileHash(tmpFile.Name())
	if err != nil {
		t.Fatalf("getFileHash() failed: %v", err)
	}

	if !bytes.Equal(hash1, hash2) {
		t.Errorf("getFileHash() returned inconsistent hashes: %x vs %x", hash1, hash2)
	}
}

// Test_getFileHash_DetectsChanges verifies that file changes are detected
// by comparing hash values before and after modification.
func Test_getFileHash_DetectsChanges(t *testing.T) {
	tmpFile, err := os.CreateTemp("", "test-change-*.txt")
	if err != nil {
		t.Fatalf("failed to create temp file: %v", err)
	}
	defer func() { _ = os.Remove(tmpFile.Name()) }()

	content1 := []byte("original content")
	if _, err := tmpFile.Write(content1); err != nil {
		t.Fatalf("failed to write to temp file: %v", err)
	}
	if err := tmpFile.Close(); err != nil {
		t.Fatalf("failed to close temp file: %v", err)
	}

	hash1, err := getFileHash(tmpFile.Name())
	if err != nil {
		t.Fatalf("getFileHash() failed: %v", err)
	}

	// Modify the file
	tmpFile, err = os.OpenFile(tmpFile.Name(), os.O_WRONLY|os.O_TRUNC, 0644)
	if err != nil {
		t.Fatalf("failed to reopen temp file: %v", err)
	}
	content2 := []byte("modified content")
	if _, err := tmpFile.Write(content2); err != nil {
		t.Fatalf("failed to write to temp file: %v", err)
	}
	if err := tmpFile.Close(); err != nil {
		t.Fatalf("failed to close temp file: %v", err)
	}

	hash2, err := getFileHash(tmpFile.Name())
	if err != nil {
		t.Fatalf("getFileHash() failed: %v", err)
	}

	if bytes.Equal(hash1, hash2) {
		t.Errorf("getFileHash() did not detect file change: both hashes are %x", hash1)
	}
}

// Test_getFileHash_DifferentFilesProduceDifferentHashes verifies that
// different file contents produce different hash values.
func Test_getFileHash_DifferentFilesProduceDifferentHashes(t *testing.T) {
	tests := []struct {
		name    string
		content []byte
	}{
		{
			name:    "content A",
			content: []byte("content A"),
		},
		{
			name:    "content B",
			content: []byte("content B"),
		},
		{
			name:    "similar but different",
			content: []byte("content A "), // trailing space
		},
	}

	hashes := make(map[string][]byte)
	for _, tt := range tests {
		tmpFile, err := os.CreateTemp("", "test-diff-*.txt")
		if err != nil {
			t.Fatalf("failed to create temp file: %v", err)
		}
		defer func() { _ = os.Remove(tmpFile.Name()) }()

		if _, err := tmpFile.Write(tt.content); err != nil {
			t.Fatalf("failed to write to temp file: %v", err)
		}
		if err := tmpFile.Close(); err != nil {
			t.Fatalf("failed to close temp file: %v", err)
		}

		hash, err := getFileHash(tmpFile.Name())
		if err != nil {
			t.Fatalf("getFileHash() failed for %s: %v", tt.name, err)
		}

		// Check for collisions with previous hashes
		for prevName, prevHash := range hashes {
			if bytes.Equal(hash, prevHash) {
				t.Errorf(
					"getFileHash() produced same hash for different contents: %s and %s both produce %x",
					prevName,
					tt.name,
					hash,
				)
			}
		}

		hashes[tt.name] = hash
	}
}

func TestParseUmask(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		raw     string
		want    int
		wantErr bool
	}{
		{
			name: "valid 0000",
			raw:  "0000",
			want: 0,
		},
		{
			name: "valid 0077",
			raw:  "0077",
			want: 0o077,
		},
		{
			name: "valid 0777",
			raw:  "0777",
			want: 0o777,
		},
		{
			name:    "invalid non octal",
			raw:     "not-octal",
			wantErr: true,
		},
		{
			name:    "invalid octal digit",
			raw:     "0888",
			wantErr: true,
		},
		{
			name:    "out of range",
			raw:     "1000",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := parseUmask(tt.raw)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("parseUmask(%q) expected error, got nil", tt.raw)
				}
				return
			}

			if err != nil {
				t.Fatalf("parseUmask(%q) unexpected error: %v", tt.raw, err)
			}
			if got != tt.want {
				t.Fatalf("parseUmask(%q)=%#o, want %#o", tt.raw, got, tt.want)
			}
		})
	}
}

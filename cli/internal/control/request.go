package control

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unicode/utf8"

	"github.com/kubebao/openbao-operator/cli/internal/operations"
	shared "github.com/kubebao/openbao-operator/client/evidence"
)

const (
	requestVersion  = "kubebao-control-request/v1"
	maxRequestBytes = 32 * 1024
)

// Request preserves intent before submission. It is neither a receipt nor executable configuration.
type Request struct {
	FormatVersion string                  `json:"formatVersion"`
	Control       *operations.Plan        `json:"control,omitempty"`
	Restart       *operations.RestartPlan `json:"restart,omitempty"`
}

func (r Request) Validate() error {
	if r.FormatVersion != requestVersion || (r.Control == nil) == (r.Restart == nil) {
		return errors.New("unsupported or invalid saved request")
	}
	if r.Control != nil {
		return r.Control.Validate()
	}
	return r.Restart.Validate()
}

func (r Request) Target() shared.Reference {
	if r.Control != nil {
		return r.Control.Target
	}
	return r.Restart.Target
}

// RequestOutput checks the destination before loading credentials. Preserve
// symlink/.. components so observation opens the caller's exact path.
func RequestOutput(path string) (string, error) {
	if strings.TrimSpace(path) == "" || strings.HasPrefix(path, "-") {
		return "", errors.New("--submit requires --request-file with a new file path")
	}
	if !filepath.IsAbs(path) {
		cwd, err := os.Getwd()
		if err != nil {
			return "", errors.New("cannot resolve request file directory")
		}
		path = cwd + string(os.PathSeparator) + path
	}
	directory, name := filepath.Split(path)
	if _, err := os.Lstat(path); name == "" || !errors.Is(err, os.ErrNotExist) {
		return "", errors.New("request file already exists or cannot be inspected. Choose a new path")
	}
	info, err := os.Stat(directory)
	if err != nil || !info.IsDir() {
		return "", errors.New("request file directory does not exist or is inaccessible")
	}
	return path, nil
}

// Publish only a complete private plan. Link fails if the destination appeared
// during the initial GET. No submission follows a publication or sync error.
func writeRequest(ctx context.Context, path string, request Request) error {
	data, err := json.Marshal(request)
	if err != nil || len(data)+1 > maxRequestBytes {
		return errors.New("cannot encode bounded request")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	directory, name := filepath.Split(path)
	root, err := os.OpenRoot(directory)
	if err != nil {
		return errors.New("cannot open request file directory")
	}
	defer func() { _ = root.Close() }()
	tmp := ".kubebao-request-" + rand.Text()
	file, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return errors.New("cannot create private request file")
	}
	defer func() { _ = root.Remove(tmp) }()
	defer func() { _ = file.Close() }()
	if _, err := file.Write(append(data, '\n')); err != nil {
		return errors.New("cannot write request file")
	}
	info, err := file.Stat()
	if err != nil || !privateRequest(info) || info.Mode().Perm() != 0o600 || file.Sync() != nil || file.Close() != nil {
		return errors.New("cannot finalize private request file")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := root.Link(tmp, name); err != nil {
		return errors.New("cannot publish new request file")
	}
	dir, err := root.Open(".")
	if err != nil {
		return errors.New("cannot open request directory for sync")
	}
	defer func() { _ = dir.Close() }()
	if saved, err := os.Lstat(path); err != nil || !os.SameFile(info, saved) || dir.Sync() != nil {
		return errors.New("cannot confirm saved request")
	}
	return nil
}

// ReadRequest bounds input, rejects links and special files, and accepts only the saved request schema.
func ReadRequest(ctx context.Context, path string) (Request, error) {
	if err := ctx.Err(); err != nil {
		return Request{}, err
	}
	directory, name := filepath.Split(path)
	if directory == "" {
		directory = "."
	}
	root, err := os.OpenRoot(directory)
	if err != nil {
		return Request{}, errors.New("cannot open request file directory")
	}
	defer func() { _ = root.Close() }()
	info, err := root.Lstat(name)
	if err != nil || !privateRequest(info) {
		return Request{}, errors.New("request must be a private regular file of at most 32 KiB")
	}
	// Nonblocking, no-follow open prevents a replacement FIFO or link from changing the file type after inspection.
	file, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return Request{}, errors.New("cannot open regular request file")
	}
	defer func() { _ = file.Close() }()
	opened, err := file.Stat()
	if err != nil || !privateRequest(opened) || !os.SameFile(info, opened) {
		return Request{}, errors.New("request must be a private regular file of at most 32 KiB")
	}
	data, err := io.ReadAll(io.LimitReader(file, maxRequestBytes+1))
	if err != nil || len(data) > maxRequestBytes {
		return Request{}, errors.New("cannot read bounded request file")
	}
	if err := ctx.Err(); err != nil {
		return Request{}, err
	}
	return decodeRequest(data)
}

func privateRequest(info os.FileInfo) bool {
	return info.Mode().IsRegular() && info.Mode().Perm()&0o077 == 0 && info.Size() <= maxRequestBytes
}

func decodeRequest(data []byte) (Request, error) {
	invalid := errors.New("invalid saved request format; use a file created with --request-file")
	if len(data) > maxRequestBytes || !utf8.Valid(data) {
		return Request{}, invalid
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	opening, err := decoder.Token()
	if err != nil || opening != json.Delim('{') {
		return Request{}, invalid
	}
	request, seen := Request{}, map[string]bool{}
	for decoder.More() {
		key, err := decoder.Token()
		name, ok := key.(string)
		if err != nil || !ok || seen[name] {
			return Request{}, invalid
		}
		seen[name] = true
		switch name {
		case "formatVersion":
			err = decoder.Decode(&request.FormatVersion)
		case "control":
			err = decoder.Decode(&request.Control)
			if request.Control == nil {
				return Request{}, invalid
			}
		case "restart":
			err = decoder.Decode(&request.Restart)
			if request.Restart == nil {
				return Request{}, invalid
			}
		default:
			return Request{}, invalid
		}
		if err != nil {
			return Request{}, invalid
		}
	}
	closing, err := decoder.Token()
	if err != nil || closing != json.Delim('}') || request.Validate() != nil {
		return Request{}, invalid
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return Request{}, invalid
	}
	return request, nil
}

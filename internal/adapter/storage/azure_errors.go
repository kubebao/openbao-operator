package storage

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"

	"github.com/kubebao/openbao-operator/internal/port/blobstore"
)

// Both the SDK and Go CDK can attach request URLs, signed query parameters
// and response bodies after the transport returns. Keep errors classifiable
// without printing those fields in Job logs or controller metrics.
type azureError struct{ cause error }

func (e azureError) Unwrap() error { return e.cause }

func (e azureError) Error() string {
	var response *azcore.ResponseError
	var certificate *tls.CertificateVerificationError
	switch {
	case errors.As(e.cause, &response):
		return fmt.Sprintf("Azure Blob request failed with HTTP %d", response.StatusCode)
	case errors.As(e.cause, &certificate):
		return "Azure Blob certificate verification failed"
	default:
		return "Azure Blob operation failed. Check the endpoint, credentials and network access."
	}
}

func azureOperationError(err error) error {
	switch {
	case err == nil, err == io.EOF: //nolint:errorlint // Only an exact io.EOF indicates a clean end of the snapshot.
		return err
	case errors.Is(err, errAzureHTTPSRequired):
		return errAzureHTTPSRequired
	case errors.Is(err, context.Canceled):
		return context.Canceled
	case errors.Is(err, context.DeadlineExceeded):
		return context.DeadlineExceeded
	default:
		return azureError{err}
	}
}

type azureHTTPSStore struct{ blobstore.BlobStore }

func (s azureHTTPSStore) Upload(ctx context.Context, key string, body io.Reader) error {
	return azureOperationError(s.BlobStore.Upload(ctx, key, body))
}

func (s azureHTTPSStore) Head(ctx context.Context, key string) (*blobstore.ObjectInfo, error) {
	info, err := s.BlobStore.Head(ctx, key)
	return info, azureOperationError(err)
}

func (s azureHTTPSStore) List(ctx context.Context, prefix string) ([]blobstore.ObjectInfo, error) {
	items, err := s.BlobStore.List(ctx, prefix)
	return items, azureOperationError(err)
}

func (s azureHTTPSStore) Delete(ctx context.Context, key string) error {
	return azureOperationError(s.BlobStore.Delete(ctx, key))
}

func (s azureHTTPSStore) DeleteBatch(ctx context.Context, keys []string) error {
	return azureOperationError(s.BlobStore.DeleteBatch(ctx, keys))
}

func (s azureHTTPSStore) Close() error {
	return azureOperationError(s.BlobStore.Close())
}

func (s azureHTTPSStore) Download(ctx context.Context, key string) (io.ReadCloser, error) {
	reader, err := s.BlobStore.Download(ctx, key)
	if err != nil {
		return nil, azureOperationError(err)
	}
	return azureHTTPSReader{reader}, nil
}

// A retried range request can fail after Download has returned.
type azureHTTPSReader struct{ io.ReadCloser }

func (r azureHTTPSReader) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	return n, azureOperationError(err)
}

func (r azureHTTPSReader) Close() error {
	return azureOperationError(r.ReadCloser.Close())
}

package openbaocluster

import (
	"errors"
	"fmt"

	"golang.org/x/net/http2"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	utilnet "k8s.io/apimachinery/pkg/util/net"

	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
)

var errTransientRead = errors.New("temporary Kubernetes read failure")

func classifyReadError(err error) error {
	// Classify the read before wrapping all failures for reconciliation.
	if operatorerrors.IsTransientKubernetesAPI(err) || interruptedRead(err) {
		err = fmt.Errorf("%w: %w", errTransientRead, err)
	}
	return err
}

func interruptedRead(err error) bool {
	// An API status can quote a connection failure in its message.
	var status apierrors.APIStatus
	if errors.As(err, &status) {
		return false
	}
	// Once the headers arrive, client-go can return a wrapped stream
	// reset or a closed connection while reading the response body.
	var streamErr http2.StreamError
	return operatorerrors.IsTransientConnection(err) || errors.As(err, &streamErr) ||
		utilnet.IsProbableEOF(err) || utilnet.IsHTTP2ConnectionLost(err)
}

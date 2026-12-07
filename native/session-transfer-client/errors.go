package main

import (
	"errors"
	"fmt"
	"syscall"
)

// Error classification
// --------------------
// The official wraps a failure in a retryableTransferError to mark it
// retryable; the terminal result reports retryable=true iff the final error is
// (or wraps) one of those. Everything else - validation problems, relay
// rejections - is not retryable.

// retryableTransferError marks a failure as worth another attempt.
type retryableTransferError struct{ err error }

func (e *retryableTransferError) Error() string { return e.err.Error() }
func (e *retryableTransferError) Unwrap() error { return e.err }

// markRetryable marks err as retryable.
func markRetryable(err error) error {
	if err == nil {
		return nil
	}
	return &retryableTransferError{err: err}
}

// validationError marks a failure as a local validation problem. It is never
// retryable; the type exists so the intent stays readable at the call site.
type validationError struct{ err error }

func (e *validationError) Error() string { return e.err.Error() }
func (e *validationError) Unwrap() error { return e.err }

func validationErrorf(format string, args ...any) error {
	return &validationError{err: fmt.Errorf(format, args...)}
}

// retryableErrorf builds a retryable error with a message.
func retryableErrorf(format string, args ...any) error {
	return markRetryable(fmt.Errorf(format, args...))
}

// retryableSyscalls are the only local failures the official treats as
// retryable: a full disk, a busy device and the file-descriptor limits.
var retryableSyscalls = []error{
	syscall.ENOSPC,
	syscall.EBUSY,
	syscall.EMFILE,
	syscall.ENFILE,
	syscall.EAGAIN,
}

// isRetryableError reports whether the failure should be retried by the host.
func isRetryableError(err error) bool {
	if err == nil {
		return false
	}
	for _, target := range retryableSyscalls {
		if errors.Is(err, target) {
			return true
		}
	}
	for err != nil {
		if _, ok := err.(*retryableTransferError); ok {
			return true
		}
		if classified, ok := err.(interface{ retryable() bool }); ok {
			return classified.retryable()
		}
		unwrapped, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = unwrapped.Unwrap()
	}
	return false
}

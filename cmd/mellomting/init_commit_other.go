//go:build !linux && !darwin

package main

import "errors"

// unsupportedCommitOps is a fail-closed stub where x/sys lacks the
// directory-FD/linkat primitives the D4 contract is written against.
type unsupportedCommitOps struct{}

var errCommitUnsupported = errors.New("local init commit needs Linux or macOS")

func defaultCommitOps() commitOps { return unsupportedCommitOps{} }

func (unsupportedCommitOps) openParent(string) (int, commitFileIdentity, error) {
	return 0, commitFileIdentity{}, errCommitUnsupported
}

func (unsupportedCommitOps) fstatParent(int) (commitFileIdentity, error) {
	return commitFileIdentity{}, errCommitUnsupported
}

func (unsupportedCommitOps) lstatInDir(int, string) (commitFileIdentity, error) {
	return commitFileIdentity{}, errCommitUnsupported
}

func (unsupportedCommitOps) createInDir(int, string, uint32) (int, commitFileIdentity, error) {
	return 0, commitFileIdentity{}, errCommitUnsupported
}

func (unsupportedCommitOps) fchownFile(int, string, int) error {
	return errCommitUnsupported
}

func (unsupportedCommitOps) fchmodFile(int, string, uint32) error {
	return errCommitUnsupported
}

func (unsupportedCommitOps) writeAll(int, string, []byte) error {
	return errCommitUnsupported
}

func (unsupportedCommitOps) fsyncFile(int, string) error {
	return errCommitUnsupported
}

func (unsupportedCommitOps) fstatFile(int, string) (commitFileIdentity, error) {
	return commitFileIdentity{}, errCommitUnsupported
}

func (unsupportedCommitOps) closeFile(int, string) error {
	return errCommitUnsupported
}

func (unsupportedCommitOps) linkInDir(int, string, string) error {
	return errCommitUnsupported
}

func (unsupportedCommitOps) unlinkInDir(int, string) error {
	return errCommitUnsupported
}

func (unsupportedCommitOps) fsyncDir(int) error {
	return errCommitUnsupported
}

// initCommitSupported reports whether this platform implements the D4
// publication contract. It does not.
const initCommitSupported = false

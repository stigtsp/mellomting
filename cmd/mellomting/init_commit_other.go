//go:build !linux && !darwin

package main

import "errors"

// defaultCommitOps is a fail-closed stub where x/sys lacks the
// directory-FD/linkat primitives the D4 contract is written against.
type unsupportedCommitOps struct{}

func defaultCommitOps() commitOps { return unsupportedCommitOps{} }

func (unsupportedCommitOps) openParent(string) (int, commitFileIdentity, error) {
	return 0, commitFileIdentity{}, errors.New("local init commit needs Linux or macOS")
}

func (unsupportedCommitOps) fstatParent(int) (commitFileIdentity, error) {
	return commitFileIdentity{}, errors.New("local init commit needs Linux or macOS")
}

func (unsupportedCommitOps) lstatInDir(int, string) (commitFileIdentity, error) {
	return commitFileIdentity{}, errors.New("local init commit needs Linux or macOS")
}

func (unsupportedCommitOps) createInDir(int, string, uint32) (int, commitFileIdentity, error) {
	return 0, commitFileIdentity{}, errors.New("local init commit needs Linux or macOS")
}

func (unsupportedCommitOps) fchownFile(int, string, int) error {
	return errors.New("local init commit needs Linux or macOS")
}

func (unsupportedCommitOps) fchmodFile(int, string, uint32) error {
	return errors.New("local init commit needs Linux or macOS")
}

func (unsupportedCommitOps) writeAll(int, string, []byte) error {
	return errors.New("local init commit needs Linux or macOS")
}

func (unsupportedCommitOps) fsyncFile(int, string) error {
	return errors.New("local init commit needs Linux or macOS")
}

func (unsupportedCommitOps) fstatFile(int, string) (commitFileIdentity, error) {
	return commitFileIdentity{}, errors.New("local init commit needs Linux or macOS")
}

func (unsupportedCommitOps) closeFile(int, string) error {
	return errors.New("local init commit needs Linux or macOS")
}

func (unsupportedCommitOps) linkInDir(int, string, string) error {
	return errors.New("local init commit needs Linux or macOS")
}

func (unsupportedCommitOps) unlinkInDir(int, string) error {
	return errors.New("local init commit needs Linux or macOS")
}

func (unsupportedCommitOps) fsyncDir(int) error {
	return errors.New("local init commit needs Linux or macOS")
}

// initCommitSupported reports whether this platform implements the D4
// publication contract. It does not.
const initCommitSupported = false

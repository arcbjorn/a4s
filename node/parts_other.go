//go:build !linux

package node

import "errors"

func bindPart(string, string, string) error {
	return errors.New("mounting a part of a volume requires Linux")
}

func releasePart(string) error { return nil }

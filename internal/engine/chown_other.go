//go:build !unix

package engine

import "os"

func inheritParentOwner(_ *os.Root, _ string) {}

func inheritDirectoryOwner(_ *os.Root, _, _ string) {}

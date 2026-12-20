//go:build e2e_bench && !unix

package main

import "os"

func notifySignals() []os.Signal {
	return []os.Signal{os.Interrupt}
}

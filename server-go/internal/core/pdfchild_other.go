//go:build !linux

package core

import (
	"errors"
	"os/exec"
)

func limitChildMemory(uint64) error { return errors.New("no memory limit on this system") }

func setChildAttrs(*exec.Cmd) {}

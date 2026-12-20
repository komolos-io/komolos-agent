//go:build !linux && !darwin && !windows

package ui

import "os"

func termWidth(*os.File) int { return 0 }

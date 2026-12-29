//go:build !darwin && !linux && !windows

package budget

func totalRAM() uint64 { return 0 }

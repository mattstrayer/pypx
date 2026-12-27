//go:build unix && !linux

package isolate

func limitMemory(uint64) error { return nil }

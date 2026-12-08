//go:build darwin && !cgo

package vm

import "fmt"

func readHostUsage(int) (hostUsage, error) {
	return hostUsage{}, fmt.Errorf("native resource accounting requires a cgo build")
}

func listHostChildren(int) ([]int, error) {
	return nil, fmt.Errorf("native process tree accounting requires a cgo build")
}

const hostStatsSource = "darwin-ps"

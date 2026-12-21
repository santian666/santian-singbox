//go:build !windows

package main

func listProcesses() ([]processInfo, error) {
	return nil, nil
}

func listProcessesMatching(_ []string) ([]processInfo, error) {
	return listProcesses()
}

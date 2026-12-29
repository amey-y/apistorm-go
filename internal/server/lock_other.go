//go:build !unix

package server

func lockDir(string) (func(), error) { return func() {}, nil }

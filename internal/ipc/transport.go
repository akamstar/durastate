package ipc

import "errors"

// ListenConfig describes the daemon endpoint.
type ListenConfig struct {
	Address string // pipe name or socket path (paths.IPCAddress)
	Group   string // OS group whose members get the operator role; DefaultGroup when empty
}

// ErrAddressInUse is returned by Listen when another daemon already
// listens on the address.
var ErrAddressInUse = errors.New("another dstate daemon is already listening")

func (cfg ListenConfig) group() string {
	if cfg.Group == "" {
		return DefaultGroup
	}
	return cfg.Group
}

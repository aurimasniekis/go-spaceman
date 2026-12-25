//go:build !linux

package hc

import "errors"

// Control groups are Linux's; runner hosts are not supported elsewhere.
var errNoCgroups = errors.New("no cgroups on this system")

func (c *Client) peerPID() (int, error) { return 0, errNoCgroups }

func procArgs(int) ([]string, error) { return nil, errNoCgroups }

func procCgroup(int) (string, error) { return "", errNoCgroups }

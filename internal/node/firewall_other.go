// SPDX-License-Identifier: Apache-2.0

//go:build !linux

package node

import "errors"

func firewallPresent() bool { return false }

func applyFirewall(fwRules) error { return errors.New("只支持 Linux") }

func probeFirewall() error { return errors.New("只支持 Linux") }

func removeFirewall() {}

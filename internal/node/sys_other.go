// SPDX-License-Identifier: Apache-2.0

//go:build !linux

package node

import "os"

func dropCache(*os.File) {}

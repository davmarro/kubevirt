//go:build linux || darwin

/*
 * This file is part of the KubeVirt project
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 *
 * Copyright The KubeVirt Authors.
 */

package storage

import (
	"context"
	"errors"
	"io"
	"syscall"

	"golang.org/x/sys/unix"
)

const terminalInputSupported = true
const terminalResizeSignal = syscall.SIGWINCH

type terminalInput struct {
	ctx context.Context
	fd  int
}

// Poll with a short timeout so restoring the terminal never leaves a read pending.
func (input terminalInput) Read(buf []byte) (int, error) {
	poll := []unix.PollFd{{Fd: int32(input.fd), Events: unix.POLLIN}}
	for input.ctx.Err() == nil {
		n, err := unix.Poll(poll, 100)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return 0, err
		}
		if n == 0 {
			continue
		}
		n, err = unix.Read(input.fd, buf)
		if errors.Is(err, unix.EINTR) || errors.Is(err, unix.EAGAIN) {
			continue
		}
		if n == 0 && err == nil {
			err = io.EOF
		}
		return n, err
	}
	return 0, input.ctx.Err()
}

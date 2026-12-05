// Copyright 2022 Su Yang
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/soulteary/apt-proxy/internal/cli"
)

// Build metadata injected via -ldflags at release time.
var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}

// run keeps exit policy at the process boundary so command dispatch can be
// verified without terminating the caller.
func run() error {
	cli.SetBuildInfo(version, commit, date)
	if len(os.Args) > 1 && os.Args[1] == "rankings" {
		return cli.RunRankings(os.Args[2:], os.Stdin, os.Stdout)
	}
	if len(os.Args) > 1 && os.Args[1] == "repository" {
		ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		err := cli.RunRepository(ctx, os.Args[2:], os.Stdout)
		cancel()
		return err
	}

	flags, err := cli.ParseFlags()
	if err != nil {
		return err
	}
	return cli.Daemon(flags)
}

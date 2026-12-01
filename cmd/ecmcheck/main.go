// Copyright (c) 2026 musemugi1980
// SPDX-License-Identifier: MIT
package main

import (
	"bufio"
	"fmt"
	"io"
	"os"

	"rechz2w/internal/ecm"
)

// ecmcheck は、録画済みの TS ファイルを ECM の抽出器に流して、
// PAT→PMT→CA 記述子→ECM の鎖がどこまで進むかを調べる診断コマンド。
// 録画中に CW 交換が走らないとき、抽出器が ECM を見つけているかを
// 実機なしで確かめるために使う。使い方は README.md を見ること。
//
// 録画中の呼び出しと同じく、188 バイトのパケット 1 つずつ Feed する
// （チャンクの区切りへの依存を調べるため、読み込みも 188 バイト単位）。

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "使い方: ecmcheck <TS ファイル>")
		os.Exit(2)
	}
	f, err := os.Open(os.Args[1])
	if err != nil {
		fmt.Fprintln(os.Stderr, "ecmcheck:", err)
		os.Exit(1)
	}
	defer f.Close()
	if err := run(f, os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "ecmcheck:", err)
		os.Exit(1)
	}
}

// run は TS を r から読み、抽出器に流して、見つけた PMT/ECM の PID と
// 最新の ECM を stdout に出す。抽出器の進み具合（PAT→PMT→ECM の発見や
// ECM の却下）は stderr に出る（抽出器の Log）。
func run(r io.Reader, stdout, stderr io.Writer) error {
	ext := ecm.New()
	ext.Log = stderr
	br := bufio.NewReader(r)
	buf := make([]byte, ecm.PacketSize)
	var nBytes int64
	for {
		n, err := io.ReadFull(br, buf)
		if n > 0 {
			ext.Feed(buf[:n])
			nBytes += int64(n)
		}
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			break
		}
		if err != nil {
			return err
		}
	}
	fmt.Fprintf(stdout, "読んだバイト数: %d（パケット数: %d）\n", nBytes, nBytes/ecm.PacketSize)
	fmt.Fprintf(stdout, "PMT の PID: %s\n", formatPIDs(ext.PMTPIDs()))
	fmt.Fprintf(stdout, "ECM の PID: %s\n", formatPIDs(ext.ECMPIDs()))
	if ecmBytes, ok := ext.Latest(); ok {
		fmt.Fprintf(stdout, "最新の ECM: %d バイト、先頭 % x\n", len(ecmBytes), ecmBytes[:min(8, len(ecmBytes))])
	} else {
		fmt.Fprintf(stdout, "最新の ECM: なし\n")
	}
	return nil
}

// formatPIDs は PID の並びを `0x0100, 0x0900` の形にする。無ければ「なし」。
func formatPIDs(pids []uint16) string {
	if len(pids) == 0 {
		return "なし"
	}
	s := ""
	for i, pid := range pids {
		if i > 0 {
			s += ", "
		}
		s += fmt.Sprintf("%#04x", pid)
	}
	return s
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

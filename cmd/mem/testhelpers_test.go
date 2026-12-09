package main

import (
	"bytes"
	"io"
	"os"
	"testing"
)

// captureStdout 捕获命令输出，用于断言 CLI 的真实打印结果。
func captureStdout(t *testing.T, fn func() error) (string, error) {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("Pipe: %v", err)
	}
	os.Stdout = w
	runErr := fn()
	w.Close()
	os.Stdout = old
	var buf bytes.Buffer
	if _, err := io.Copy(&buf, r); err != nil {
		t.Fatalf("Copy: %v", err)
	}
	return buf.String(), runErr
}

// withStdin 替换 stdin/stdout 后运行 fn，返回被捕获的标准输出。
func withStdin(t *testing.T, input string, fn func() error) (string, error) {
	t.Helper()
	oldIn, oldOut := os.Stdin, os.Stdout
	inR, inW, err := os.Pipe()
	if err != nil {
		t.Fatalf("Pipe(stdin): %v", err)
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatalf("Pipe(stdout): %v", err)
	}
	os.Stdin, os.Stdout = inR, outW
	go func() {
		_, _ = inW.WriteString(input)
		inW.Close()
	}()
	runErr := fn()
	outW.Close()
	os.Stdin, os.Stdout = oldIn, oldOut
	var buf bytes.Buffer
	if _, err := io.Copy(&buf, outR); err != nil {
		t.Fatalf("Copy: %v", err)
	}
	return buf.String(), runErr
}

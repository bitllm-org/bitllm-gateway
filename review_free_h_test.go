package main

import (
	"bytes"
	"io"
)

func bytesR(b []byte) io.Reader { return bytes.NewReader(b) }

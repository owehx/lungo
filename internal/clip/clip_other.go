//go:build !(darwin && cgo)

// Package clip reads images from this Mac's clipboard, so they can be pasted on a machine
// (engine.ShareClipboard). Only on a Mac.
package clip

import "errors"

// Supported says whether this computer's clipboard can be read here.
const Supported = false

func Change(string) int64                 { return 0 }
func Image(string, int, int64) []byte     { return nil }
func SetForTest(board string, png []byte) {}
func Text(string) (string, bool)          { return "", false }
func Files(string) []string               { return nil }
func SetText(string, string) error        { return errNone }
func SetImage(string, []byte) error       { return errNone }

var errNone = errors.New("there's no clipboard to use here: it's the person's Mac's")

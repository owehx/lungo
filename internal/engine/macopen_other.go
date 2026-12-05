//go:build !darwin

package engine

func quarantine(string)        {}
func setSource(string, string) {}
func sourceOf(string) string   { return "" }
func quarantined(string) bool  { return false }

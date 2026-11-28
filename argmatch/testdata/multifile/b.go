package main

// The file right after the first instrumented one, which argmatch once
// skipped.

type Inner struct{ Name string }

// Mixed's scalar field comes after its pointer, but is walked first.
type Mixed struct {
	P    *Inner
	Name string
}

func (m Mixed) G() {}

package main

// The first instrumented file of the package (files are compiled in name
// order: a.go, b.go, main.go).

type A string

func (a A) F() {}

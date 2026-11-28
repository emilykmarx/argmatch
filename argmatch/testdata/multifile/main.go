package main

import "fmt"

func main() {
	A("needle").F()
	Mixed{P: &Inner{Name: "needle"}, Name: "needle"}.G()
	fmt.Println("done")
}

// Package fixture holds functions whose funlen counts the tests know: each
// was checked against funlen v0.2.0 (golangci-lint v2.16.0).
package fixture

import "fmt"

// Server has a method.
type Server struct{}

// Set has a method on a generic receiver.
type Set[T comparable] struct{}

// plain is 2 lines and 2 statements: funlen doesn't count its comment line.
func plain() {
	x := 1
	// a comment
	fmt.Println(x)
}

// Handle is a method on a pointer receiver.
func (s *Server) Handle() {
	fmt.Println(s)
}

// Add is a method on a generic receiver.
func (s *Set[T]) Add(v T) {
	fmt.Println(v)
}

func init() {
	fmt.Println("one")
}

// counted is 32 lines and 23 statements. funlen counts an if's body and not
// its else, a select's cases and not their bodies, and a function literal
// only when it is assigned, deferred or run as a goroutine.
func counted(c bool, ch chan int) {
	if c {
		fmt.Println(1)
		fmt.Println(2)
	} else {
		fmt.Println(3)
	}
	for i := 0; i < 2; i++ {
		fmt.Println(i)
	}
	switch {
	case c:
		fmt.Println(4)
	default:
		fmt.Println(5)
	}
	select {
	case v := <-ch:
		fmt.Println(v)
	default:
	}
	f := func() {
		fmt.Println(6)
		fmt.Println(7)
	}
	defer func() { fmt.Println(8) }()
	go func() { fmt.Println(9) }()
	run(func() { fmt.Println(10) })
	{
		fmt.Println(11)
	}
	/* a block comment
	   over two lines counts as one */
	f()
	// one
	// two
}

func run(f func()) { f() }

func init() {
	fmt.Println("two")
}

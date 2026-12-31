//go:build windows

package fixture

import "fmt"

// plain has a second declaration, as a function in a _windows.go file may,
// longer than the first: 3 lines and 3 statements.
func plain() {
	fmt.Println(1)
	fmt.Println(2)
	fmt.Println(3)
}

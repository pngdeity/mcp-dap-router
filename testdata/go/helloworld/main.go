package main

import "fmt"

type Pair struct {
	X int
	Y int
}

func main() {
	p := Pair{X: 6, Y: 7}
	sum := p.X + p.Y
	fmt.Printf("GO_RESULT sum=%d\n", sum)
}

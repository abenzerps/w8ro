package main

import (
	"fmt"
	"github.com/abenzerps/w8ro/internal/productchannel"
	"github.com/abenzerps/w8ro/internal/update"
)

func main() { fmt.Println(update.Endpoint()); fmt.Printf("%x\n", productchannel.PinnedKeys()) }

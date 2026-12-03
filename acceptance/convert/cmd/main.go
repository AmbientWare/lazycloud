// Command cmd runs convert.Run on the JSON convert.Spec it reads on
// standard input.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"

	"github.com/AmbientWare/lazycloud/acceptance/convert"
)

func main() {
	var spec convert.Spec
	err := json.NewDecoder(os.Stdin).Decode(&spec)
	if err == nil {
		err = convert.Run(context.Background(), spec)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "convert:", err)
		os.Exit(1)
	}
}

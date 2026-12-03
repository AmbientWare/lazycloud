//go:build ignore

package main

import (
	"log"
	"os"

	"github.com/AmbientWare/lazycloud/internal/images"
)

func main() {
	if err := os.WriteFile("../../deploy/images/python/Dockerfile", []byte(images.PythonBaseDockerfile()), 0o644); err != nil {
		log.Fatal(err)
	}
}

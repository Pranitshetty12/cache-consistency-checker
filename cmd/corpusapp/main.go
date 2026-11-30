// Command corpusapp serves one corpus app.
package main

import (
	"flag"
	"log"

	"github.com/Pranitshetty12/cache-consistency-checker/corpus"
)

func main() {
	app := flag.String("app", "", "app name")
	variant := flag.String("variant", "buggy", "buggy or fixed")
	flag.Parse()
	if *variant != "buggy" && *variant != "fixed" {
		log.Fatalf("bad variant %q", *variant)
	}
	log.Fatal(corpus.Serve(*app, *variant == "fixed"))
}

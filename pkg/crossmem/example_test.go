package crossmem_test

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/muthuishere/crossmemcli/pkg/crossmem"
)

// An application can write the same qa.jsonl as `crossmem export`, keeping it
// up to date, under its own memory limit.
func ExampleClient_Export() {
	c, err := crossmem.New(crossmem.Options{MemoryPercent: 3, Notice: os.Stderr})
	if err != nil {
		fmt.Println(err)
		return
	}
	res, err := c.Export(context.Background(), crossmem.ConvExportOptions{
		Out:         "qa",
		Slim:        true,
		Incremental: true,
	})
	if err != nil {
		fmt.Println(err)
		return
	}
	fmt.Println(*res.Added, "new pairs in", res.QAFile)
}

// Pairs can be received one at a time, without a file.
func ExampleClient_ExportPairs() {
	c, err := crossmem.New(crossmem.Options{Notice: io.Discard})
	if err != nil {
		fmt.Println(err)
		return
	}
	words := 0
	_, err = c.ExportPairs(context.Background(), crossmem.ConvExportOptions{Since: "7d", Slim: true},
		func(pair crossmem.QARecord) error {
			// The gate is held while this runs: be quick, and do not call
			// back into crossmem.
			words += len(strings.Fields(pair.Q))
			return nil
		})
	if err != nil {
		fmt.Println(err)
		return
	}
	fmt.Println(words, "words asked this week")
}

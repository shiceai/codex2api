package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/shiceai/codex2api/internal/codex/clientshape"
)

// runPending 从标准输入读 npm 的版本文档（npm view @openai/codex@<版本> --json name version optionalDependencies），
// 校验是完整的正式发布（见 clientshape.ParseRelease）；这个版本不在核对表里、又比表里的都新时打印它，否则什么都不打印。
// 给了 -version 时文档必须是这个版本；-force 时不看核对表，校验通过就打印（重抓已核对过的版本，检查流水线本身）。
func runPending(args []string) error {
	fs := flag.NewFlagSet("pending", flag.ExitOnError)
	table := fs.String("table", "", "核对表（internal/codex/client-versions.json）")
	want := fs.String("version", "", "文档必须是这个版本（可选）")
	force := fs.Bool("force", false, "不看核对表，校验通过就打印")
	_ = fs.Parse(args)
	if *table == "" {
		return errors.New("pending: 要给 -table")
	}
	doc, err := io.ReadAll(io.LimitReader(os.Stdin, 1<<20))
	if err != nil {
		return err
	}
	v, err := clientshape.ParseRelease(doc)
	if err != nil {
		return err
	}
	if *want != "" && v != *want {
		return fmt.Errorf("pending: npm 上是 %s，不是 %s", v, *want)
	}
	if *force {
		fmt.Println(v)
		return nil
	}
	raw, err := os.ReadFile(*table)
	if err != nil {
		return err
	}
	t, err := clientshape.ParseTable(raw)
	if err != nil {
		return err
	}
	for _, e := range t.Versions {
		if !clientshape.Newer(v, e.Version) {
			fmt.Fprintf(os.Stderr, "%s 不比核对表里的 %s 新\n", v, e.Version)
			return nil
		}
	}
	fmt.Println(v)
	return nil
}

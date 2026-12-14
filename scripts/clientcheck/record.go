package main

import (
	"errors"
	"flag"
	"fmt"
	"os"

	"github.com/shiceai/codex2api/internal/codex/clientshape"
)

// tableKeep 是核对表留几条：官方一周发几个版本，留够两三个月，旧程序（形态摘要不同）的版本也还在表里。
const tableKeep = 40

// runRecord 比对实抓的形态和基准：一致时把版本记进核对表（摘要用基准的），不一致时报错、不改表。不给 -captured 时
// 不比对，直接按基准记：流水线的实抓任务已经比对过，提交任务只拿到版本号。
func runRecord(args []string) error {
	fs := flag.NewFlagSet("record", flag.ExitOnError)
	table := fs.String("table", "", "核对表（internal/codex/client-versions.json）")
	baseline := fs.String("baseline", "", "基准（internal/codex/client-shape.json）")
	captured := fs.String("captured", "", "这次实抓的形态（clientcheck shape 的输出）；不给时按基准记")
	version := fs.String("version", "", "这次实抓的 CLI 版本")
	_ = fs.Parse(args)
	if *table == "" || *baseline == "" || *version == "" {
		return errors.New("record: 要给 -table、-baseline、-version")
	}
	if _, ok := clientshape.ParseVersion(*version); !ok {
		return fmt.Errorf("record: 版本号 %q 不是正式版", *version)
	}
	want, err := readShape(*baseline)
	if err != nil {
		return err
	}
	if *captured != "" {
		got, err := readShape(*captured)
		if err != nil {
			return err
		}
		if !got.Equal(want) {
			return fmt.Errorf("record: %s 的请求形态和基准不同，没记进核对表", *version)
		}
	}
	raw, err := os.ReadFile(*table)
	if err != nil {
		return err
	}
	t, err := clientshape.ParseTable(raw)
	if err != nil {
		return err
	}
	if !t.Add(*version, want.ID(), tableKeep) {
		fmt.Printf("%s 已在核对表里\n", *version)
		return nil
	}
	if err := os.WriteFile(*table, t.Format(), 0o644); err != nil {
		return err
	}
	fmt.Printf("已把 %s 记进核对表（形态 %s）\n", *version, want.ID())
	return nil
}

func readShape(path string) (clientshape.Shape, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return clientshape.Shape{}, err
	}
	s, err := clientshape.Parse(raw)
	if err != nil {
		return clientshape.Shape{}, fmt.Errorf("%s: %w", path, err)
	}
	return s, nil
}

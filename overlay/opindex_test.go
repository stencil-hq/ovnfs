package overlay

import (
	"fmt"
	"testing"
)

func TestOpIndexDependencies(t *testing.T) {
	// Keep the workers stopped while we advance the queue out of order.
	f := &FS{applyLimit: new(int)}
	queue := func(paths, changes []string) *hostOp {
		f.enqueueNow(paths, changes, nil, nil)
		return f.ops[len(f.ops)-1]
	}
	link := queue([]string{"src", "d/a"}, []string{"d/a"})
	if f.changing("src") != nil || f.queuedOn("src") != link || f.changing("d") != link || f.queuedOn("d/ab") != nil {
		t.Fatal("link must touch both names but change only its destination")
	}
	other := queue([]string{"unrelated"}, nil)
	rename := queue([]string{"d/a", "d/b"}, nil)
	sibling := queue([]string{"d/c"}, nil)
	dir := queue([]string{"d"}, nil)
	if rename.deps != 1 || sibling.deps != 0 || dir.deps != 3 || f.queuedOn("d/a/child") != link {
		t.Fatal("lost, duplicated or reordered dependencies on related paths")
	}
	f.urgent = map[*hostOp]int{rename: 1}
	if f.next() != link {
		t.Fatal("urgent rename overtook its link")
	}
	f.end(link)
	if f.next() != rename || f.queuedOn("d/a") != rename || f.queuedOn("src") != nil {
		t.Fatal("retiring link did not leave the rename ready and first")
	}
	f.end(rename)
	if dir.deps != 1 || f.queuedOn("d/b") != dir || f.queuedOn("d/c") != sibling {
		t.Fatal("directory change must still wait for the sibling")
	}
	f.end(sibling)
	f.end(dir)
	f.end(other)
	if f.queuedOn("") != nil {
		t.Fatal("retired operations still block the root")
	}
}

func BenchmarkOpIndex(b *testing.B) {
	for _, tc := range []struct {
		name  string
		batch int
		path  string
	}{
		{"single", 1, "target/debug/deps/build/cache/artifact%d"},
		{"siblings", 4, "target/debug/deps/build/cache/artifact%d"},
		{"branches", 32, "target/debug/deps/build%d/cache/artifact"},
		{"same", 32, "target/debug/deps/build/cache/artifact"},
		{"queue", 128, "target/debug/deps/build/cache/artifact%d"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			ops := make([]hostOp, tc.batch)
			for i := range ops {
				p := tc.path
				if tc.name != "same" {
					p = fmt.Sprintf(p, i)
				}
				ops[i].paths = []string{p}
			}
			var x opIndex
			b.ReportAllocs()
			for b.Loop() {
				for i := range ops {
					x.add(&ops[i], ops[i].paths)
				}
				for i := range ops {
					x.each(ops[i].paths[0], func(*hostOp) bool { return false })
					x.remove(&ops[i], ops[i].paths)
				}
			}
		})
	}
}

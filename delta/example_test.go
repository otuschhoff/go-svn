package delta_test

import (
	"bytes"
	"compress/zlib"
	"context"
	"fmt"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/svn"
)

func ExampleApplyWindow() {
	win := delta.Window{
		SourceLength: 6,
		TargetLength: 15,
		Ops: []delta.Op{
			{Kind: delta.OpSource, Offset: 0, Length: 6},
			{Kind: delta.OpNew, Offset: 0, Length: 3},
			{Kind: delta.OpTarget, Offset: 6, Length: 6},
		},
		NewData: []byte("go-"),
	}
	out, err := delta.ApplyWindow([]byte("hello "), win)
	if err != nil {
		panic(err)
	}
	fmt.Println(string(out))
	// Output: hello go-go-go-
}

func ExampleSendStream() {
	var wire bytes.Buffer
	writer := delta.NewSvndiffWriter(&wire, 2, zlib.DefaultCompression)
	sum, err := delta.SendString("line 1\nline 2\n", "line 1\nupdated line 2\n", writer)
	if err != nil {
		panic(err)
	}

	reader, err := delta.NewSvndiffReader(bytes.NewReader(wire.Bytes()))
	if err != nil {
		panic(err)
	}
	var rebuilt bytes.Buffer
	if _, err := delta.Apply(bytes.NewReader([]byte("line 1\nline 2\n")), &rebuilt, reader, &sum); err != nil {
		panic(err)
	}
	fmt.Print(rebuilt.String())
	// Output:
	// line 1
	// updated line 2
}

func ExamplePathDriver() {
	ctx := context.Background()
	builder := delta.NewTreeBuilder()
	root, err := builder.OpenRoot(ctx, 0)
	if err != nil {
		panic(err)
	}
	err = delta.PathDriver(ctx, root, []string{"trunk/README.md", "trunk"}, 0, func(ctx context.Context, parent delta.DirEditor, relpath string) (delta.DirEditor, error) {
		if relpath == "trunk" {
			return parent.AddDirectory(ctx, relpath, nil)
		}
		f, fErr := parent.AddFile(ctx, relpath, nil)
		if fErr != nil {
			return nil, fErr
		}
		wh, wErr := f.ApplyTextDelta(ctx, nil)
		if wErr != nil {
			return nil, wErr
		}
		sum, sErr := delta.SendContents([]byte("# Project\n"), wh)
		if sErr != nil {
			return nil, sErr
		}
		return nil, f.Close(ctx, &sum)
	})
	if err != nil {
		panic(err)
	}
	_ = root.Close(ctx)
	_ = builder.CloseEdit(ctx)
	fmt.Print(string(builder.Root().Children["trunk"].Children["README.md"].Content))
	// Output: # Project
}

func ExampleTreeBuilder() {
	ctx := context.Background()
	r1 := delta.NewTreeBuilder()
	root1, _ := r1.OpenRoot(ctx, 0)
	f1, _ := root1.AddFile(ctx, "hello.txt", nil)
	wh1, _ := f1.ApplyTextDelta(ctx, nil)
	sum1, _ := delta.SendContents([]byte("v1"), wh1)
	_ = f1.Close(ctx, &sum1)
	_ = root1.Close(ctx)
	_ = r1.CloseEdit(ctx)

	// Clone r1's snapshot so editing r2 leaves r1 immutable.
	r2 := delta.NewTreeBuilderFrom(r1.Root().Clone())
	root2, _ := r2.OpenRoot(ctx, 1)
	f2, _ := root2.OpenFile(ctx, "hello.txt", 1)
	wh2, _ := f2.ApplyTextDelta(ctx, &sum1)
	sum2, _ := delta.SendString("v1", "v2", wh2)
	_ = f2.Close(ctx, &sum2)
	_ = root2.Close(ctx)
	_ = r2.CloseEdit(ctx)

	fmt.Println(string(r1.Root().Children["hello.txt"].Content), string(r2.Root().Children["hello.txt"].Content))
	// Output: v1 v2
}

func ExampleDepthFilter() {
	ctx := context.Background()
	builder := delta.NewTreeBuilder()
	filtered := delta.DepthFilter(builder, svn.DepthFiles, "")
	root, _ := filtered.OpenRoot(ctx, 0)
	f, _ := root.AddFile(ctx, "README.txt", nil)
	_ = f.Close(ctx, nil)
	sub, _ := root.AddDirectory(ctx, "sub", nil)
	nested, _ := sub.AddFile(ctx, "sub/ignored.txt", nil)
	_ = nested.Close(ctx, nil)
	_ = sub.Close(ctx)
	_ = root.Close(ctx)
	_ = filtered.CloseEdit(ctx)

	fmt.Println(builder.Root().Children["README.txt"] != nil, builder.Root().Children["sub"] != nil)
	// Output: true false
}

package spec

import (
	"text/template"
	"text/template/parse"
)

// ref 是模板中的一次字段引用，如 {{.params.sql}} 记为 root=params、key=sql
type ref struct {
	root, key string
	// inScope 为 false 表示位于 range / with 内部，此时 . 已不是根数据，只用于 .params 的保守检查
	inScope bool
}

// collectRefs 遍历模板语法树，收集全部字段引用
func collectRefs(t *template.Template) []ref {
	var refs []ref
	for _, tt := range t.Templates() {
		if tt.Tree != nil && tt.Tree.Root != nil {
			walk(tt.Tree.Root, true, &refs)
		}
	}
	return refs
}

func walk(n parse.Node, inScope bool, refs *[]ref) {
	switch n := n.(type) {
	case *parse.ListNode:
		if n == nil {
			return
		}
		for _, c := range n.Nodes {
			walk(c, inScope, refs)
		}
	case *parse.ActionNode:
		walk(n.Pipe, inScope, refs)
	case *parse.PipeNode:
		if n == nil {
			return
		}
		for _, c := range n.Cmds {
			walk(c, inScope, refs)
		}
	case *parse.CommandNode:
		for _, a := range n.Args {
			walk(a, inScope, refs)
		}
	case *parse.FieldNode:
		*refs = append(*refs, newRef(n.Ident, inScope))
	case *parse.VariableNode:
		// $.params.x 始终指向根数据
		if len(n.Ident) > 1 && n.Ident[0] == "$" {
			*refs = append(*refs, newRef(n.Ident[1:], true))
		}
	case *parse.ChainNode:
		walk(n.Node, inScope, refs)
	case *parse.IfNode:
		walkBranch(&n.BranchNode, inScope, inScope, refs)
	case *parse.RangeNode:
		walkBranch(&n.BranchNode, inScope, false, refs)
	case *parse.WithNode:
		walkBranch(&n.BranchNode, inScope, false, refs)
	case *parse.TemplateNode:
		walk(n.Pipe, inScope, refs)
	}
}

func walkBranch(b *parse.BranchNode, pipeScope, bodyScope bool, refs *[]ref) {
	walk(b.Pipe, pipeScope, refs)
	walk(b.List, bodyScope, refs)
	walk(b.ElseList, pipeScope, refs)
}

func newRef(ident []string, inScope bool) ref {
	r := ref{root: ident[0], inScope: inScope}
	if len(ident) > 1 {
		r.key = ident[1]
	}
	return r
}

/*
Copyright The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package taintpatch flags a merge patch without an optimistic lock in a function that changes
// Node taints. JSON merge patch replaces lists wholesale, and so does strategic merge patch for
// taints (no patch merge key), so a patch built from a stale Node drops taints other writers
// added since it was read (#3753).
package taintpatch

import (
	"go/ast"
	"go/types"

	"golang.org/x/tools/go/analysis"
)

const (
	clientPkg = "sigs.k8s.io/controller-runtime/pkg/client"
	corePkg   = "k8s.io/api/core/v1"
)

var Analyzer = &analysis.Analyzer{
	Name: "taintpatch",
	Doc:  "flags client.MergeFrom or StrategicMergeFrom without MergeFromWithOptimisticLock in a function that changes Node taints (#3753)",
	Run:  run,
}

func run(pass *analysis.Pass) (any, error) {
	for _, f := range pass.Files {
		ast.Inspect(f, func(n ast.Node) bool {
			var body *ast.BlockStmt
			switch fn := n.(type) {
			case *ast.FuncDecl:
				body = fn.Body
			case *ast.FuncLit:
				body = fn.Body
			}
			if body != nil && changesTaints(pass, body) {
				inspectOwn(body, func(n ast.Node) {
					if call, ok := n.(*ast.CallExpr); ok && unlockedMergeFrom(pass, call) {
						pass.Reportf(call.Pos(), "Node taints are a list that merge and strategic merge patches replace; pass client.MergeFromWithOptimisticLock{} (#3753)")
					}
				})
			}
			return true
		})
	}
	return nil, nil
}

// inspectOwn visits the function body without descending into nested function literals,
// which are checked on their own.
func inspectOwn(body *ast.BlockStmt, visit func(ast.Node)) {
	ast.Inspect(body, func(n ast.Node) bool {
		if _, ok := n.(*ast.FuncLit); ok {
			return false
		}
		if n != nil {
			visit(n)
		}
		return true
	})
}

func changesTaints(pass *analysis.Pass, body *ast.BlockStmt) bool {
	found := false
	inspectOwn(body, func(n ast.Node) {
		if as, ok := n.(*ast.AssignStmt); ok {
			for _, lhs := range as.Lhs {
				found = found || isNodeTaints(pass, lhs)
			}
		}
	})
	return found
}

func isNodeTaints(pass *analysis.Pass, e ast.Expr) bool {
	for {
		switch x := e.(type) {
		case *ast.IndexExpr:
			e = x.X
		case *ast.ParenExpr:
			e = x.X
		case *ast.SelectorExpr:
			if x.Sel.Name == "Taints" && isNamed(pass.TypesInfo.TypeOf(x.X), corePkg, "NodeSpec") {
				return true
			}
			e = x.X
		default:
			return false
		}
	}
}

func unlockedMergeFrom(pass *analysis.Pass, call *ast.CallExpr) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	fn, ok := pass.TypesInfo.Uses[sel.Sel].(*types.Func)
	if !ok || fn.Pkg() == nil || fn.Pkg().Path() != clientPkg {
		return false
	}
	switch fn.Name() {
	case "MergeFrom":
		return true
	case "MergeFromWithOptions", "StrategicMergeFrom":
		for _, arg := range call.Args[1:] {
			if isNamed(pass.TypesInfo.TypeOf(arg), clientPkg, "MergeFromWithOptimisticLock") {
				return false
			}
		}
		return true
	}
	return false
}

func isNamed(t types.Type, pkg, name string) bool {
	if p, ok := t.(*types.Pointer); ok {
		t = p.Elem()
	}
	n, ok := t.(*types.Named)
	return ok && n.Obj().Pkg() != nil && n.Obj().Pkg().Path() == pkg && n.Obj().Name() == name
}

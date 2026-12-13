// Copyright 2011 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package ir

// Strongly connected components.
//
// Run analysis on minimal sets of mutually recursive functions
// or single non-recursive functions, bottom up.
//
// Finding these sets is finding strongly connected components
// by reverse topological order in the static call graph.
// The algorithm (known as Tarjan's algorithm) for doing that is taken from
// Sedgewick, Algorithms, Second Edition, p. 482, with two adaptations.
//
// First, a closure function (fn.IsClosure()) cannot be
// the root of a connected component. Refusing to use it as a root forces
// it into the component of the function in which it appears.  This is
// more convenient for escape analysis.
//
// Second, each function becomes two virtual nodes in the graph,
// with numbers n and n+1. We record the function's node number as n
// but search from node n+1. If the search tells us that the component
// number (minVisitGen) is n+1, we know that this is a trivial component: one function
// plus its closures. If the search tells us that the component number is
// n, then there was a path from node n+1 back to node n, meaning that
// the function set is mutually recursive. The escape analysis can be
// more precise when analyzing a single non-recursive function than
// when analyzing a set of mutually recursive functions.

type bottomUpVisitor struct {
	analyze  func([]*Func, bool)
	visitgen uint32
	curMin   uint32
	nodeID   map[*Func]uint32
	stack    []*Func
	doFunc   func(Node) bool
}

// VisitFuncsBottomUp invokes analyze on the ODCLFUNC nodes listed in list.
// It calls analyze with successive groups of functions, working from
// the bottom of the call graph upward. Each time analyze is called with
// a list of functions, every function on that list only calls other functions
// on the list or functions that have been passed in previous invocations of
// analyze. Closures appear in the same list as their outer functions.
// The lists are as short as possible while preserving those requirements.
// (In a typical program, many invocations of analyze will be passed just
// a single function.) The boolean argument 'recursive' passed to analyze
// specifies whether the functions on the list are mutually recursive.
// If recursive is false, the list consists of only a single function and its closures.
// If recursive is true, the list may still contain only a single function,
// if that function is itself recursive.
func VisitFuncsBottomUp(list []*Func, analyze func(list []*Func, recursive bool)) {
	var v bottomUpVisitor
	v.analyze = analyze
	v.nodeID = make(map[*Func]uint32, len(list))
	v.doFunc = v.visitNode
	for _, n := range list {
		if !n.IsClosure() {
			v.visit(n)
		}
	}
}

func (v *bottomUpVisitor) visitEdge(defn Node) {
	if defn != nil {
		if m := v.visit(defn.(*Func)); m < v.curMin {
			v.curMin = m
		}
	}
}

func (v *bottomUpVisitor) visitNode(n Node) bool {
	v.walkNode(n)
	return false
}

func (v *bottomUpVisitor) walkNodes(list Nodes) {
	for _, n := range list {
		if n != nil {
			v.walkNode(n)
		}
	}
}

func (v *bottomUpVisitor) walkNode(n Node) {
	switch x := n.(type) {
	case *Name:
		if x.Class == PFUNC {
			v.visitEdge(x.Defn)
		}
	case *BasicLit:
		if len(x.init) != 0 {
			v.walkNodes(x.init)
		}
	case *NilExpr:
		if len(x.init) != 0 {
			v.walkNodes(x.init)
		}
	case *Decl:
		if x.X != nil && x.X.Class == PFUNC {
			v.visitEdge(x.X.Defn)
		}
	case *BranchStmt:
		if len(x.init) != 0 {
			v.walkNodes(x.init)
		}
	case *LabelStmt:
		if len(x.init) != 0 {
			v.walkNodes(x.init)
		}
	case *BlockStmt:
		if len(x.init) != 0 {
			v.walkNodes(x.init)
		}
		v.walkNodes(x.List)
	case *AssignStmt:
		if len(x.init) != 0 {
			v.walkNodes(x.init)
		}
		if x.X != nil {
			v.walkNode(x.X)
		}
		if x.Y != nil {
			v.walkNode(x.Y)
		}
	case *AssignListStmt:
		if len(x.init) != 0 {
			v.walkNodes(x.init)
		}
		v.walkNodes(x.Lhs)
		v.walkNodes(x.Rhs)
	case *CallExpr:
		if len(x.init) != 0 {
			v.walkNodes(x.init)
		}
		if x.Fun != nil {
			v.walkNode(x.Fun)
		}
		v.walkNodes(x.Args)
		if x.DeferAt != nil {
			v.walkNode(x.DeferAt)
		}
		for _, ka := range x.KeepAlive {
			if ka != nil && ka.Class == PFUNC {
				v.visitEdge(ka.Defn)
			}
		}
	case *SelectorExpr:
		if op := x.Op(); op == ODOTMETH || op == OMETHVALUE || op == OMETHEXPR {
			if fn := MethodExprName(x); fn != nil {
				v.visitEdge(fn.Defn)
			}
		}
		if len(x.init) != 0 {
			v.walkNodes(x.init)
		}
		if x.X != nil {
			v.walkNode(x.X)
		}
		if x.Prealloc != nil {
			v.walkNode(x.Prealloc)
		}
	case *IfStmt:
		if len(x.init) != 0 {
			v.walkNodes(x.init)
		}
		if x.Cond != nil {
			v.walkNode(x.Cond)
		}
		v.walkNodes(x.Body)
		v.walkNodes(x.Else)
	case *BinaryExpr:
		if len(x.init) != 0 {
			v.walkNodes(x.init)
		}
		if x.X != nil {
			v.walkNode(x.X)
		}
		if x.Y != nil {
			v.walkNode(x.Y)
		}
	case *UnaryExpr:
		if len(x.init) != 0 {
			v.walkNodes(x.init)
		}
		if x.X != nil {
			v.walkNode(x.X)
		}
	case *ConvExpr:
		if len(x.init) != 0 {
			v.walkNodes(x.init)
		}
		if x.X != nil {
			v.walkNode(x.X)
		}
	case *StarExpr:
		if len(x.init) != 0 {
			v.walkNodes(x.init)
		}
		if x.X != nil {
			v.walkNode(x.X)
		}
	case *AddrExpr:
		if len(x.init) != 0 {
			v.walkNodes(x.init)
		}
		if x.X != nil {
			v.walkNode(x.X)
		}
		if x.Prealloc != nil {
			v.walkNode(x.Prealloc)
		}
	case *IndexExpr:
		if len(x.init) != 0 {
			v.walkNodes(x.init)
		}
		if x.X != nil {
			v.walkNode(x.X)
		}
		if x.Index != nil {
			v.walkNode(x.Index)
		}
	case *SliceExpr:
		if len(x.init) != 0 {
			v.walkNodes(x.init)
		}
		if x.X != nil {
			v.walkNode(x.X)
		}
		if x.Low != nil {
			v.walkNode(x.Low)
		}
		if x.High != nil {
			v.walkNode(x.High)
		}
		if x.Max != nil {
			v.walkNode(x.Max)
		}
	case *ReturnStmt:
		if len(x.init) != 0 {
			v.walkNodes(x.init)
		}
		v.walkNodes(x.Results)
	case *ForStmt:
		if len(x.init) != 0 {
			v.walkNodes(x.init)
		}
		if x.Cond != nil {
			v.walkNode(x.Cond)
		}
		if x.Post != nil {
			v.walkNode(x.Post)
		}
		v.walkNodes(x.Body)
	case *RangeStmt:
		if len(x.init) != 0 {
			v.walkNodes(x.init)
		}
		if x.X != nil {
			v.walkNode(x.X)
		}
		if x.Key != nil {
			v.walkNode(x.Key)
		}
		if x.Value != nil {
			v.walkNode(x.Value)
		}
		v.walkNodes(x.Body)
		if x.Prealloc != nil {
			v.walkNode(x.Prealloc)
		}
	case *ClosureExpr:
		v.visitEdge(x.Func)
		if len(x.init) != 0 {
			v.walkNodes(x.init)
		}
		if x.Prealloc != nil {
			v.walkNode(x.Prealloc)
		}
	default:
		switch n.Op() {
		case OTYPE:
			if len(n.Init()) == 0 {
				return
			}
		case ODOTMETH, OMETHVALUE, OMETHEXPR:
			if fn := MethodExprName(n); fn != nil {
				v.visitEdge(fn.Defn)
			}
		case OCLOSURE:
			v.visitEdge(n.(*ClosureExpr).Func)
		}
		DoChildren(n, v.doFunc)
	}
}

func (v *bottomUpVisitor) visit(n *Func) uint32 {
	if id := v.nodeID[n]; id > 0 {
		// already visited
		return id
	}

	v.visitgen++
	id := v.visitgen
	v.nodeID[n] = id
	v.visitgen++
	minVisitGen := v.visitgen
	v.stack = append(v.stack, n)

	savedMin := v.curMin
	v.curMin = minVisitGen
	v.walkNodes(n.Body)
	minVisitGen = v.curMin
	v.curMin = savedMin

	if (minVisitGen == id || minVisitGen == id+1) && !n.IsClosure() {
		// This node is the root of a strongly connected component.

		// The original minVisitGen was id+1. If the bottomUpVisitor found its way
		// back to id, then this block is a set of mutually recursive functions.
		// Otherwise, it's just a lone function that does not recurse.
		recursive := minVisitGen == id

		// Remove connected component from stack and mark v.nodeID so that future
		// visits return a large number, which will not affect the caller's min.
		var i int
		for i = len(v.stack) - 1; i >= 0; i-- {
			x := v.stack[i]
			v.nodeID[x] = ^uint32(0)
			if x == n {
				break
			}
		}
		block := v.stack[i:]
		// Call analyze on this set of functions.
		v.stack = v.stack[:i]
		v.analyze(block, recursive)
	}

	return minVisitGen
}

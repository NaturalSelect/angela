package session

// TreeNode is one session of a Tree.
type TreeNode struct {
	Session Session
	// Depth is the number of ancestors the session has inside the tree, so
	// the root is 0.
	Depth int
}

// Tree is a top-level session and every session below it, depth first,
// each parent before its children and the children in creation order.
type Tree struct {
	Nodes []TreeNode
}

// Root is the top-level session the tree hangs from.
func (t Tree) Root() Session {
	return t.Nodes[0].Session
}

// Cost is what the whole tree has spent. Every session's cost is rolled up
// into all of its ancestors when it ends, however it ends, so the root
// already holds the total and summing the nodes would count a descendant
// once per ancestor. A session still running has not rolled up yet, so the
// figure lags until it finishes.
func (t Tree) Cost() float64 {
	return t.Root().Cost
}

// TokenUsage is the lifetime tokens of the whole tree. Unlike the cost,
// tokens are never rolled up, so each session counts once.
func (t Tree) TokenUsage() TokenUsage {
	var total TokenUsage
	for _, node := range t.Nodes {
		total = total.add(node.Session.TokenUsage())
	}
	return total
}

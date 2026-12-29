package render

import (
	"strings"

	"charm.land/lipgloss/v2"
	"charm.land/lipgloss/v2/tree"
)

// Node is one entry in an ownership or containment tree.
type Node struct {
	Label    string
	Children []Node
}

// Tree renders nodes with rounded branch connectors.
func Tree(root Node, indent string) string {
	rendered := build(root).
		Enumerator(tree.RoundedEnumerator).
		EnumeratorStyle(lipgloss.NewStyle().Faint(true).PaddingRight(1)).
		IndenterStyle(lipgloss.NewStyle().Faint(true).PaddingRight(1)).
		String()
	lines := strings.Split(rendered, "\n")
	for i, line := range lines {
		lines[i] = indent + strings.TrimRight(line, " ")
	}
	return strings.Join(lines, "\n") + "\n"
}

func build(node Node) *tree.Tree {
	t := tree.Root(node.Label)
	for _, child := range node.Children {
		if len(child.Children) == 0 {
			t.Child(child.Label)
			continue
		}
		t.Child(build(child))
	}
	return t
}

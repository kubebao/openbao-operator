package render

import (
	"strings"

	"charm.land/lipgloss/v2"
	"charm.land/lipgloss/v2/table"
	"charm.land/lipgloss/v2/tree"
)

// Field is one label and value in an aligned list.
type Field struct {
	Label string
	Value string
}

// Fields aligns labels in a column. Values may contain styled text and line breaks.
func Fields(fields []Field, indent string) string {
	return AlignedFields(fields, indent, LabelWidth(fields))
}

// LabelWidth returns the widest label across groups, so separate sections can share one value column.
func LabelWidth(groups ...[]Field) int {
	width := 0
	for _, fields := range groups {
		for _, f := range fields {
			width = max(width, lipgloss.Width(f.Label))
		}
	}
	return width
}

// AlignedFields renders fields with a fixed label column width.
func AlignedFields(fields []Field, indent string, labelWidth int) string {
	var b strings.Builder
	for _, f := range fields {
		pad := strings.Repeat(" ", max(labelWidth-lipgloss.Width(f.Label), 0)+2)
		continuation := indent + strings.Repeat(" ", labelWidth+2)
		value := strings.ReplaceAll(f.Value, "\n", "\n"+continuation)
		b.WriteString(indent + Faint(f.Label) + pad + value + "\n")
	}
	return b.String()
}

// Parts keeps each fact intact, starting a new line between facts as needed.
func Parts(width int, parts ...string) string {
	var lines []string
	for _, part := range parts {
		if part == "" {
			continue
		}
		if n := len(lines); n > 0 && Width(lines[n-1])+3+Width(part) <= width {
			lines[n-1] += " · " + part
		} else {
			lines = append(lines, part)
		}
	}
	return strings.Join(lines, "\n")
}

// FitFields keeps a shared label column when possible. A value that needs
// more space starts on the next line, so even narrow views retain full IDs.
func FitFields(fields []Field, indent string, width int) string {
	labels := LabelWidth(fields)
	available := width - Width(indent) - labels - 2
	var b strings.Builder
	for _, f := range fields {
		parts := strings.Split(f.Value, " · ")
		f.Value = Parts(available, parts...)
		if Width(f.Value) <= available && strings.Count(f.Value, "\n") < 2 {
			b.WriteString(AlignedFields([]Field{f}, indent, labels))
			continue
		}
		b.WriteString(indent + Faint(f.Label) + "\n")
		prefix := indent + "  "
		b.WriteString(Indent(Parts(width-Width(prefix), parts...), prefix) + "\n")
	}
	return b.String()
}

// Table renders a borderless table with emphasised headers, like kubectl output.
func Table(headers []string, rows [][]string, indent string) string {
	if len(rows) == 0 {
		return ""
	}
	t := table.New().
		Headers(headers...).
		Rows(rows...).
		Border(lipgloss.HiddenBorder()).
		BorderTop(false).BorderBottom(false).BorderLeft(false).BorderRight(false).
		BorderHeader(false).BorderColumn(false).
		StyleFunc(func(row, col int) lipgloss.Style {
			style := lipgloss.NewStyle()
			if col < len(headers)-1 {
				style = style.PaddingRight(2)
			}
			if row == table.HeaderRow {
				style = style.Bold(true)
			}
			return style
		})
	lines := strings.Split(t.String(), "\n")
	for i, line := range lines {
		lines[i] = indent + strings.TrimRight(line, " ")
	}
	return strings.Join(lines, "\n") + "\n"
}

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

// Inventory switches to stacked fields when long resource names or UIDs
// would make table rows wrap across columns. Never shorten an identity.
func Inventory(headers []string, rows [][]string, indent string, width int) string {
	tableText := Table(headers, rows, indent)
	if width <= 0 || Width(tableText) <= width {
		return tableText
	}
	var b strings.Builder
	fields := make([]Field, len(headers))
	for i, row := range rows {
		if i > 0 {
			b.WriteByte('\n')
		}
		for col, value := range row {
			fields[col] = Field{Label: headers[col], Value: value}
		}
		b.WriteString(Fields(fields, indent))
	}
	return b.String()
}

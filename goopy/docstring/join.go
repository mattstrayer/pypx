package docstring

import "strings"

// descriptionBuffer joins the lines of a description. Appending to a string field
// copies the text so far, so a description that runs for many lines would take time
// quadratic in its length.
type descriptionBuffer struct {
	parts map[*string]*strings.Builder
}

// add appends text to *dst, separated by a space from what *dst holds.
func (d *descriptionBuffer) add(dst *string, text string) {
	b := d.parts[dst]
	if b == nil {
		if d.parts == nil {
			d.parts = map[*string]*strings.Builder{}
		}
		b = &strings.Builder{}
		b.WriteString(*dst)
		d.parts[dst] = b
	}
	if b.Len() > 0 {
		b.WriteByte(' ')
	}
	b.WriteString(text)
}

// flush stores each joined description in its field. A field is not read until then.
func (d *descriptionBuffer) flush() {
	for dst, b := range d.parts {
		*dst = b.String()
	}
	clear(d.parts)
}

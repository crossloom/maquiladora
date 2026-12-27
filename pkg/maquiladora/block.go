package maquiladora

import "slices"

// a directive of nginx, haproxy or httpd, or a block of them. arguments are
// plain values, quotes are added where the server needs them
type Block struct {
	Name string
	Args []string
	Body []*Block
	// has a body, even an empty one
	Open bool
}

// Add appends a directive
func (b *Block) Add(name string, args ...string) *Block {
	d := &Block{Name: name, Args: args}
	b.Body = append(b.Body, d)
	return d
}

// Block appends a directive with a body, or a section of haproxy
func (b *Block) Block(name string, args ...string) *Block {
	d := b.Add(name, args...)
	d.Open = true
	return d
}

func (b *Block) is(name string, args []string) bool {
	return b.Name == name && len(args) <= len(b.Args) && slices.Equal(b.Args[:len(args)], args)
}

// Find returns the first directive with this name whose arguments start with
// args, or nil. it does not look into blocks
func (b *Block) Find(name string, args ...string) *Block {
	for _, d := range b.Body {
		if d.is(name, args) {
			return d
		}
	}
	return nil
}

// Remove drops every directive Find would return
func (b *Block) Remove(name string, args ...string) {
	b.Body = slices.DeleteFunc(b.Body, func(d *Block) bool { return d.is(name, args) })
}

// Clone copies the block and everything in it
func (b *Block) Clone() *Block {
	c := *b
	c.Args = slices.Clone(b.Args)
	c.Body = make([]*Block, len(b.Body))
	for i, d := range b.Body {
		c.Body[i] = d.Clone()
	}
	return &c
}

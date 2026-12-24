package bind

import (
	"slices"
	"sort"

	"oneyaml.dev/go/internal/parse"
)

// The events of anchored nodes are kept in b.log so that aliases can bring the
// nodes in again. This file is the only way to them, and whatever makes a node
// from them counts it first, in nodes and bytes: replayed for an alias the
// binder follows, Define for nodes another source gives to a binder, and handOut
// for the nodes a yaml.v3 hook's value refers to, which are built for every call.

// record appends an event of an anchored node.
func (b *Binder) record(ev *parse.Event) { b.log = append(b.log, *ev) }

// recorded counts the log as it stands, to mark where a range starts.
func (b *Binder) recorded() int { return len(b.log) }

// bringIn counts one recorded event that is about to be used again. The source
// of the events states what a node costs.
func (b *Binder) bringIn(ev *parse.Event, off int) error {
	switch ev.Kind {
	// An alias below an aliased node is a node too, with its name; what it
	// names is counted as that is brought in.
	case parse.Scalar, parse.SequenceStart, parse.MappingStart, parse.Alias:
		return b.charge(b.in.Cost(ev), off)
	}
	return nil
}

// replayed returns the event at pos of the log, counted unless it has been.
func (b *Binder) replayed(pos int, counted bool) (parse.Event, error) {
	ev := b.log[pos]
	if counted {
		return ev, nil
	}
	return ev, b.bringIn(&ev, ev.Start)
}

// handOut is for the yaml.v3 dialect, whose Nodes are built for every call and
// hold their text in strings of their own. It returns the events of the targets of the given aliases, and of the
// aliases inside them, in the order they were defined. Targets recorded from
// mark on are inside the node being handed out and are left to it. Nothing is
// copied: the events stay as they are for as long as anything holds them.
func (b *Binder) handOut(aliases []logRange, mark, off int) ([][]parse.Event, error) {
	if len(aliases) == 0 {
		return nil, nil
	}
	seen := map[int]bool{}
	var ranges []logRange
	for len(aliases) > 0 {
		r := aliases[len(aliases)-1]
		aliases = aliases[:len(aliases)-1]
		if seen[r.start] || r.start >= mark || r.end > len(b.log) || r.start >= r.end {
			continue
		}
		seen[r.start] = true
		ranges = append(ranges, r)
		for i := r.start; i < r.end; i++ {
			if err := b.bringIn(&b.log[i], off); err != nil {
				return nil, err
			}
		}
		aliases = append(aliases, b.within(r)...)
	}
	sort.Slice(ranges, func(i, j int) bool { return ranges[i].start < ranges[j].start })
	out := make([][]parse.Event, len(ranges))
	for i, r := range ranges {
		out[i] = b.log[r.start:r.end:r.end]
	}
	b.logShared, b.aliasState = true, true
	return out, nil
}

// Outer is what the node given to a method refers to: the targets of its
// aliases, outside it or within, and the logs they are recorded in. A binder that decodes the
// node looks a target up only when it reads an alias to it, and replays it where
// it stands, so a decode costs what it reads and not what the whole node does.
type Outer struct {
	log  []parse.Event
	ext  []extern   // the targets that aliases of log name in an earlier Outer
	refs []logRange // the targets the node itself names

	// names is made from refs by the first decode that looks a name up, for all
	// the decodes below the node: the targets of each name, in the order they
	// were written.
	names map[string][]extern
}

// An extern is a target in the log of an Outer.
type extern struct {
	o *Outer
	r logRange
}

// In an alias event, and in the logRange taken from it, a start below zero names
// b.ext[-1-start] instead of a place in the binder's own log.

// target returns what the range r, taken from the log of o, stands for.
func (o *Outer) target(r logRange) extern {
	if r.start < 0 {
		return o.ext[-1-r.start]
	}
	return extern{o, r}
}

// start is the offset of the node that the target defines.
func (t extern) start() int { return t.o.log[t.r.start].Start }

// lookup finds the target of an alias of this name written at offset at: the
// latest definition before it.
func (o *Outer) lookup(name, src []byte, at int) (extern, bool) {
	if o.names == nil {
		o.names = make(map[string][]extern, len(o.refs))
		for _, r := range o.refs {
			t := o.target(r)
			def := &t.o.log[t.r.start]
			key := src[def.AnchorStart:def.AnchorEnd]
			o.names[string(key)] = append(o.names[string(key)], t)
		}
		for _, ts := range o.names {
			slices.SortFunc(ts, func(x, y extern) int { return x.start() - y.start() })
		}
	}
	ts := o.names[string(name)]
	i := sort.Search(len(ts), func(i int) bool { return ts[i].start() >= at })
	if i == 0 {
		return extern{}, false
	}
	return ts[i-1], true
}

// outerFor keeps the targets of the given aliases, or returns nil when there is
// none.
func (b *Binder) outerFor(aliases []logRange) *Outer {
	refs := aliases[:0]
	for _, r := range aliases {
		if r.start < 0 || r.start < r.end && r.end <= len(b.log) {
			refs = append(refs, r)
		}
	}
	if len(refs) == 0 {
		return nil
	}
	b.logShared, b.aliasState = true, true
	return &Outer{log: b.log[:len(b.log):len(b.log)], ext: b.ext[:len(b.ext):len(b.ext)], refs: refs}
}

// Borrow lets the aliases that b reads in the current document refer to the
// targets that o has for their names.
func (b *Binder) Borrow(o *Outer) { b.outer, b.aliasState = o, true }

// refer returns the range that stands for the target t in this binder.
func (b *Binder) refer(t extern) logRange {
	i, ok := b.extAt[t]
	if !ok {
		if b.extAt == nil {
			b.extAt = map[extern]int{}
		}
		i = len(b.ext)
		b.aliasState = true
		b.ext = append(b.ext, t)
		b.extAt[t] = i
	}
	return logRange{-1 - i, -1 - i}
}

// borrowed returns the event at pos of the log of o, counted like any other that
// is brought in again.
func (b *Binder) borrowed(o *Outer, pos int) (parse.Event, error) {
	ev := o.log[pos]
	if ev.Kind == parse.Alias {
		r := b.refer(o.target(logRange{ev.AnchorStart, ev.AnchorEnd}))
		ev.AnchorStart, ev.AnchorEnd = r.start, r.end
	}
	// This read's bound on a scalar may be tighter than the one it was first read
	// under.
	if err := b.checkScalar(&ev); err != nil {
		return ev, err
	}
	return ev, b.bringIn(&ev, ev.Start)
}

// within returns the targets of the aliases recorded in r. It reads the range
// once, however many hook calls refer to it.
func (b *Binder) within(r logRange) []logRange {
	if in, ok := b.inner[r]; ok {
		return in
	}
	var in []logRange
	for _, e := range b.log[r.start:r.end] {
		if e.Kind == parse.Alias {
			in = append(in, logRange{e.AnchorStart, e.AnchorEnd})
		}
	}
	if b.inner == nil {
		b.aliasState = true
		b.inner = map[logRange][]logRange{}
	}
	b.inner[r] = in
	return in
}

// Define counts and takes in one event of an anchored node that was defined
// outside what this binder reads, so that aliases to it resolve.
func (b *Binder) Define(ev *parse.Event) error {
	e := *ev
	if err := b.bringIn(&e, e.Start); err != nil {
		return err
	}
	return b.define(e)
}

// define takes in an event that has been counted.
func (b *Binder) define(e parse.Event) error {
	own, from, open := b.own, b.recorded(), len(b.open)
	err := b.track(&e)
	b.own = own
	// The outermost node is counted now, so the first alias that reads it adds
	// nothing. An anchor inside it is brought in again by an alias to it.
	if open == 0 && e.AnchorEnd > e.AnchorStart && (e.Kind == parse.Scalar || len(b.open) > 0) {
		if b.paid == nil {
			b.aliasState = true
			b.paid = map[int]bool{}
		}
		b.paid[from] = true
	}
	return err
}

// Predefine is Define for the events of several nodes, each complete, in the
// order they were defined.
func (b *Binder) Predefine(evs []parse.Event) error {
	for i := range evs {
		if err := b.Define(&evs[i]); err != nil {
			return err
		}
	}
	return nil
}

// expand starts replaying the target of the alias event ev. The next event is
// the first event of the target node.
func (b *Binder) expand(ev *parse.Event) {
	if ev.AnchorStart < 0 {
		t := b.ext[-1-ev.AnchorStart]
		b.replays = append(b.replays, replay{from: t.o, pos: t.r.start, end: t.r.end})
		return
	}
	counted := b.paid[ev.AnchorStart]
	if counted {
		delete(b.paid, ev.AnchorStart)
	}
	b.replays = append(b.replays, replay{pos: ev.AnchorStart, end: ev.AnchorEnd, counted: counted})
}

// resetAliasState drops what only aliases leave behind, before the next
// document. Most documents leave none, and a method's decode resets a binder
// each time it runs, so the callers test aliasState first.
func (b *Binder) resetAliasState() {
	if b.logShared {
		// What was handed out still reads it, and ext with it.
		b.log, b.ext, b.logShared = nil, nil, false
	}
	b.ext = b.ext[:0]
	b.inner, b.paid, b.extAt, b.outer = nil, nil, nil, nil
	b.aliasState = false
}

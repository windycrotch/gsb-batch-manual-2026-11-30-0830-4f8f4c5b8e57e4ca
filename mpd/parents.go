package mpd

// SetParents sets the parent pointers for all children.
// Call this after xml.Unmarshal of MPD to set the parent pointers.
//
// It also re-establishes the links for an MPD that has been reassembled, so
// that every Period, AdaptationSet and Representation points at the element
// that actually contains it, and not at an element from an earlier tree.
func (m *MPD) SetParents() {
	for _, p := range m.Periods {
		if p == nil {
			continue
		}
		p.SetParent(m)
		p.SetParents()
	}
}

// AppendPeriod appends a Period to the MPD and sets parent pointer.
func (m *MPD) AppendPeriod(p *Period) {
	m.Periods = append(m.Periods, p)
	p.SetParent(m)
}

// SetParents sets the parent pointers for all children of p.
//
// It sets the parent of AdaptationSets, EmptyAdaptationSets, Representations
// and SubRepresentations. It does not set the parent of the Period itself,
// since a Period does not know its MPD. Use MPD.SetParents or
// MPD.AppendPeriod for that.
func (p *Period) SetParents() {
	for _, a := range p.AdaptationSets {
		if a == nil {
			continue
		}
		a.SetParent(p)
		a.SetParents()
	}
	for _, a := range p.EmptyAdaptationSets {
		if a == nil {
			continue
		}
		a.SetParent(p)
		a.SetParents()
	}
}

// AppendAdaptationSet appends an AdaptationSet to the Period and sets parent pointer.
func (p *Period) AppendAdaptationSet(a *AdaptationSetType) {
	p.AdaptationSets = append(p.AdaptationSets, a)
	a.SetParent(p)
}

// SetParents sets the parent pointers for all children of a.
func (a *AdaptationSetType) SetParents() {
	for _, r := range a.Representations {
		if r == nil {
			continue
		}
		r.SetParent(a)
		r.SetParents()
	}
}

// AppendRepresentation appends a Representation to the AdaptationSet and sets parent pointer.
func (a *AdaptationSetType) AppendRepresentation(r *RepresentationType) {
	a.Representations = append(a.Representations, r)
	r.SetParent(a)
}

// SetParents sets the parent pointers for all children of r.
func (r *RepresentationType) SetParents() {
	for _, sr := range r.SubRepresentations {
		if sr == nil {
			continue
		}
		sr.SetParent(r)
	}
}

// AppendSubRepresentation appends a SubRepresentation to the Representation and sets parent pointer.
func (r *RepresentationType) AppendSubRepresentation(sr *SubRepresentationType) {
	r.SubRepresentations = append(r.SubRepresentations, sr)
	sr.SetParent(r)
}

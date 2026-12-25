package entity

// groupMark is the Name of a registry record that holds what one machine says about a group (PRD-30). It has the form of
// the trace a moved session leaves (movedPrefix), with a target that no session can have: every version since 2.10 hides
// such a record from lists, broadcasts and clean-up, and passes it on, signature included, because it has no field of its
// own. The statements are in Cwd.
const groupMark = movedPrefix + "rsap-group/00000000"

// GroupRecord is the record id of machine with the statements body.
func GroupRecord(id ID, machine, body string) Entity {
	return Entity{ID: id, Machine: machine, Role: RoleBG, Status: StatusStopped, Name: groupMark, Cwd: body}
}

// GroupBody returns the statements of a group record; ok is false for everything else.
func (e *Entity) GroupBody() (body string, ok bool) {
	if e.Name != groupMark || e.Label != LabelNone || e.SessionID != "" {
		return "", false
	}
	return e.Cwd, true
}

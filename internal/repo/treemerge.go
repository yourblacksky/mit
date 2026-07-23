package repo

import (
	"sort"
	"strings"
)

// mergeLabels names the two sides inside conflict markers.
type mergeLabels struct {
	ours   string
	theirs string
}

// mergeOutcome accumulates the result of a recursive tree merge.
type mergeOutcome struct {
	textConflicts   []string
	binaryConflicts []string
	markers         map[string]string // conflicted path -> blob ID with markers
}

func (o *mergeOutcome) conflicts() []string {
	if len(o.binaryConflicts) != 0 {
		return o.binaryConflicts
	}
	return o.textConflicts
}

// mergeTreeIDs performs a three-way merge of two trees against their common
// ancestor. Equal subtree hashes short-circuit whole directories. Text files
// modified on both sides are merged line by line; conflicts keep conflict
// markers in a synthesized blob recorded in the outcome.
func (r *Repository) mergeTreeIDs(baseID, oursID, theirsID string, labels mergeLabels) (string, *mergeOutcome, error) {
	outcome := &mergeOutcome{markers: make(map[string]string)}
	merged, err := r.mergeTreesRecursive(baseID, oursID, theirsID, "", labels, outcome)
	if err != nil {
		return "", nil, err
	}
	sort.Strings(outcome.textConflicts)
	sort.Strings(outcome.binaryConflicts)
	if len(outcome.binaryConflicts) != 0 {
		return "", outcome, nil
	}
	return merged, outcome, nil
}
func (r *Repository) mergeTreesRecursive(baseID, oursID, theirsID, prefix string, labels mergeLabels, outcome *mergeOutcome) (string, error) {
	switch {
	case oursID == theirsID:
		return oursID, nil
	case baseID == oursID:
		return theirsID, nil
	case baseID == theirsID:
		return oursID, nil
	}
	baseTree, err := r.loadTreeOrEmpty(baseID)
	if err != nil {
		return "", err
	}
	oursTree, err := r.loadTreeOrEmpty(oursID)
	if err != nil {
		return "", err
	}
	theirsTree, err := r.loadTreeOrEmpty(theirsID)
	if err != nil {
		return "", err
	}
	baseEntries, oursEntries, theirsEntries := baseTree.entryMap(), oursTree.entryMap(), theirsTree.entryMap()
	names := make(map[string]bool, len(baseEntries)+len(oursEntries)+len(theirsEntries))
	for name := range baseEntries {
		names[name] = true
	}
	for name := range oursEntries {
		names[name] = true
	}
	for name := range theirsEntries {
		names[name] = true
	}
	ordered := make([]string, 0, len(names))
	for name := range names {
		ordered = append(ordered, name)
	}
	sort.Strings(ordered)

	var mergedEntries []TreeEntry
	var conflicts []string
	for _, name := range ordered {
		baseEntry, baseOK := baseEntries[name]
		oursEntry, oursOK := oursEntries[name]
		theirsEntry, theirsOK := theirsEntries[name]
		path := prefix + name

		oursTreeEntry := oursOK && oursEntry.Type == "tree"
		theirsTreeEntry := theirsOK && theirsEntry.Type == "tree"
		if oursTreeEntry || theirsTreeEntry {
			// Type changes between file and directory cannot be reconciled.
			if (oursOK && !oursTreeEntry && theirsOK && theirsTreeEntry) ||
				(theirsOK && !theirsTreeEntry && oursOK && oursTreeEntry) ||
				(baseOK && baseEntry.Type == "tree" && ((oursOK && !oursTreeEntry) || (theirsOK && !theirsTreeEntry))) {
				if !optionalEntryEqual(oursEntry, oursOK, theirsEntry, theirsOK) {
					outcome.binaryConflicts = append(outcome.binaryConflicts, path)
					continue
				}
			}
			childBase := ""
			if baseOK && baseEntry.Type == "tree" {
				childBase = baseEntry.ID
			}
			childOurs, childTheirs := "", ""
			if oursTreeEntry {
				childOurs = oursEntry.ID
			}
			if theirsTreeEntry {
				childTheirs = theirsEntry.ID
			}
			mergedChild, err := r.mergeTreesRecursive(childBase, childOurs, childTheirs, path+"/", labels, outcome)
			if err != nil {
				return "", err
			}
			if mergedChild != "" {
				mergedEntries = append(mergedEntries, TreeEntry{Name: name, Type: "tree", ID: mergedChild})
			}
			continue
		}

		merged, keep, err := r.mergeBlobEntries(baseEntry, baseOK, oursEntry, oursOK, theirsEntry, theirsOK, path, labels, outcome)
		if err != nil {
			return "", err
		}
		if keep {
			mergedEntries = append(mergedEntries, TreeEntry{Name: name, Type: "blob", ID: merged})
		}
	}
	if len(outcome.binaryConflicts) != 0 || len(conflicts) != 0 {
		return "", nil
	}
	id, err := r.writeTree(Tree{Version: treeVersion, Entries: mergedEntries})
	if err != nil {
		return "", err
	}
	return id, nil
}
func optionalEntryEqual(a TreeEntry, aOK bool, b TreeEntry, bOK bool) bool {
	return aOK == bOK && (!aOK || a == b)
}

// mergeBlobEntries applies the file-level three-way rule. When both sides
// changed a text file relative to the base, it runs a line-level diff3 merge
// and stores the merged (or conflict-marked) content as a new blob.
func (r *Repository) mergeBlobEntries(baseEntry TreeEntry, baseOK bool, oursEntry TreeEntry, oursOK bool, theirsEntry TreeEntry, theirsOK bool, path string, labels mergeLabels, outcome *mergeOutcome) (string, bool, error) {
	switch {
	case optionalEntryEqual(oursEntry, oursOK, theirsEntry, theirsOK):
		return oursEntry.ID, oursOK, nil
	case optionalEntryEqual(oursEntry, oursOK, baseEntry, baseOK):
		return theirsEntry.ID, theirsOK, nil
	case optionalEntryEqual(theirsEntry, theirsOK, baseEntry, baseOK):
		return oursEntry.ID, oursOK, nil
	}
	// Both sides changed the path relative to the base. Only attempt content
	// merge when the file exists on both sides; modify/delete stays a
	// whole-file conflict.
	if !oursOK || !theirsOK {
		outcome.binaryConflicts = append(outcome.binaryConflicts, path)
		return "", false, nil
	}
	mergedID, clean, err := r.mergeBlobContents(baseEntry, baseOK, oursEntry, theirsEntry, path, labels)
	if err != nil {
		return "", false, err
	}
	if mergedID == "" {
		outcome.binaryConflicts = append(outcome.binaryConflicts, path)
		return "", false, nil
	}
	if !clean {
		outcome.textConflicts = append(outcome.textConflicts, path)
		outcome.markers[path] = mergedID
	}
	return mergedID, true, nil
}

// mergeBlobContents assembles base/ours/theirs file contents and attempts a
// line-level merge. It returns "" when content merge is not applicable
// (binary data or oversized inputs), leaving the whole-file conflict to the
// caller.
func (r *Repository) mergeBlobContents(baseEntry TreeEntry, baseOK bool, oursEntry, theirsEntry TreeEntry, path string, labels mergeLabels) (string, bool, error) {
	oursBlob, err := r.loadBlob(oursEntry.ID)
	if err != nil {
		return "", false, err
	}
	theirsBlob, err := r.loadBlob(theirsEntry.ID)
	if err != nil {
		return "", false, err
	}
	if oursBlob.Size > maxTextMergeSize || theirsBlob.Size > maxTextMergeSize {
		return "", false, nil
	}
	var baseContent []byte
	if baseOK {
		baseBlob, err := r.loadBlob(baseEntry.ID)
		if err != nil {
			return "", false, err
		}
		if baseBlob.Size > maxTextMergeSize {
			return "", false, nil
		}
		baseContent, err = r.assembleBlob(baseBlob)
		if err != nil {
			return "", false, err
		}
	}
	oursContent, err := r.assembleBlob(oursBlob)
	if err != nil {
		return "", false, err
	}
	theirsContent, err := r.assembleBlob(theirsBlob)
	if err != nil {
		return "", false, err
	}
	if isBinaryData(baseContent) || isBinaryData(oursContent) || isBinaryData(theirsContent) {
		return "", false, nil
	}
	mergedLines, clean := mergeText(
		splitLines(baseContent), splitLines(oursContent), splitLines(theirsContent),
		labels.ours, labels.theirs)
	var content strings.Builder
	for _, line := range mergedLines {
		content.WriteString(line)
	}
	mergedBlob, err := r.ingestBytes([]byte(content.String()), path, oursBlob.Mode)
	if err != nil {
		return "", false, err
	}
	id, err := r.writeBlob(mergedBlob)
	if err != nil {
		return "", false, err
	}
	return id, clean, nil
}

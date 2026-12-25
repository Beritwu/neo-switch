package provider

import (
	"fmt"
	"strings"

	"github.com/yldm-ai/neo-switch/internal/protocol"
	"github.com/yldm-ai/neo-switch/internal/translate"
)

// acpInputPlan is built before any session or prompt is sent. It maps each
// outbound input block and attachment to a stable reference, preserves their
// order and tool ownership, and tracks which segment delivers each attachment.
// It never stores attachment bytes or message text.
type acpInputPlan struct {
	blocks         []protocol.InputBlockRecord
	attachments    []protocol.AttachmentRecord
	msgRefs        map[int]string
	attByContent   map[int][]int
	attContentIdx  []int
	historyCovered int
}

func acpMessageRef(index int) string {
	return fmt.Sprintf("M%04d", index+1)
}

func acpAttachmentRef(index int) string {
	return fmt.Sprintf("A%04d", index)
}

// classifyACPAttachment decides whether an inline attachment can be delivered
// through the Antigravity ACP path. Omitted attachments always carry a reason;
// they are never counted as delivered.
func classifyACPAttachment(mimeType string, size int, acceptImages bool) (disposition, reason string) {
	mimeType = strings.ToLower(strings.TrimSpace(mimeType))
	if size <= 0 {
		return "omitted", "missing_attachment_data"
	}
	if strings.HasPrefix(mimeType, "image/") {
		if acceptImages {
			return "delivered", ""
		}
		return "omitted", "image_prompt_capability_disabled"
	}
	if mimeType == "" {
		return "omitted", "unknown_mime_type"
	}
	if strings.HasPrefix(mimeType, "text/") || mimeType == "application/json" || mimeType == "application/pdf" ||
		mimeType == "application/xml" || strings.HasSuffix(mimeType, "+json") || strings.HasSuffix(mimeType, "+xml") {
		return "omitted", "text_document_not_transferable"
	}
	return "omitted", "binary_not_transferable"
}

func (p *acpInputPlan) addAttachment(contentIndex int, ownership, mimeType string, size int, acceptImages bool) (int, string) {
	idx := len(p.attachments) + 1
	rec := protocol.AttachmentRecord{
		Index: idx, Ref: acpAttachmentRef(idx), Name: fmt.Sprintf("attachment-%d", idx),
		MIMEType: mimeType, SizeBytes: size, Ownership: ownership,
	}
	disposition, reason := classifyACPAttachment(mimeType, size, acceptImages)
	rec.Disposition, rec.Reason = disposition, reason
	p.attachments = append(p.attachments, rec)
	p.attContentIdx = append(p.attContentIdx, contentIndex)
	sliceIdx := len(p.attachments) - 1
	if p.attByContent == nil {
		p.attByContent = map[int][]int{}
	}
	p.attByContent[contentIndex] = append(p.attByContent[contentIndex], sliceIdx)
	return sliceIdx, rec.Ref
}

// buildACPInputPlan walks the request once, validating attachments before any
// upstream generation starts. In strict mode an attachment ACP cannot deliver
// rejects the whole request (with index, type and reason); compat keeps its
// historical behavior and records caller-visible omission diagnostics.
func buildACPInputPlan(req translate.Request, acceptImages bool) (*acpInputPlan, error) {
	plan := &acpInputPlan{msgRefs: map[int]string{}, attByContent: map[int][]int{}}
	var unsupported []protocol.AttachmentRecord
	for i, content := range req.Contents {
		if content == nil {
			continue
		}
		ref := acpMessageRef(i)
		plan.msgRefs[i] = ref
		block := protocol.InputBlockRecord{Order: i + 1, Ref: ref, Role: content.Role, Kind: "text"}
		kinds := map[string]bool{}
		for _, part := range content.Parts {
			if part == nil {
				continue
			}
			block.Parts++
			if part.Text != "" {
				kinds["text"] = true
			}
			if part.InlineData != nil {
				kinds["image"] = true
				attIdx, attRef := plan.addAttachment(i, "message:"+ref, part.InlineData.MIMEType, len(part.InlineData.Data), acceptImages)
				block.AttachmentRefs = append(block.AttachmentRefs, attRef)
				if plan.attachments[attIdx].Disposition == "omitted" {
					unsupported = append(unsupported, plan.attachments[attIdx])
				}
			}
			if part.FunctionCall != nil {
				kinds["tool_call"] = true
				toolRef := shortToolRef(part.FunctionCall.ID, part.FunctionCall.Name)
				block.ToolRefs = appendUniqueString(block.ToolRefs, toolRef)
			}
			if part.FunctionResponse != nil {
				kinds["tool_result"] = true
				toolRef := shortToolRef(part.FunctionResponse.ID, part.FunctionResponse.Name)
				block.ToolRefs = appendUniqueString(block.ToolRefs, toolRef)
				for _, media := range part.FunctionResponse.Parts {
					if media == nil || media.InlineData == nil {
						continue
					}
					attIdx, attRef := plan.addAttachment(i, "tool_result:"+toolRef, media.InlineData.MIMEType, len(media.InlineData.Data), acceptImages)
					block.AttachmentRefs = append(block.AttachmentRefs, attRef)
					if plan.attachments[attIdx].Disposition == "omitted" {
						unsupported = append(unsupported, plan.attachments[attIdx])
					}
				}
			}
		}
		if len(kinds) == 0 {
			block.Kind = "empty"
		} else if len(kinds) > 1 {
			block.Kind = "mixed"
		} else {
			for k := range kinds {
				block.Kind = k
			}
		}
		plan.blocks = append(plan.blocks, block)
	}
	if len(unsupported) > 0 {
		parts := make([]string, 0, len(unsupported))
		for _, att := range unsupported {
			parts = append(parts, fmt.Sprintf("#%d %s type=%s reason=%s", att.Index, att.Name, att.MIMEType, att.Reason))
		}
		message := "attachments required by the request cannot be delivered over Antigravity ACP: " + strings.Join(parts, "; ")
		if acpStrict(req) {
			return plan, protocol.Errorf(protocol.ReasonAttachmentUnsupported, protocol.StageValidation, false, 400, "invalid_request_error",
				message+"; no request was sent")
		}
		if req.Trace != nil {
			for _, att := range unsupported {
				req.Trace.AddDiagnostic(protocol.Diagnostic{
					Code: protocol.ReasonAttachmentUnsupported, Stage: protocol.StageValidation,
					Message:  fmt.Sprintf("compat attachment %s (index %d, type %s) was not delivered: %s; the omission note in the prompt is not counted as delivery", att.Name, att.Index, att.MIMEType, att.Reason),
					Severity: "warning", ReasonCode: protocol.ReasonAttachmentUnsupported,
				})
			}
		}
	}
	return plan, nil
}

func appendUniqueString(items []string, item string) []string {
	if item == "" {
		return items
	}
	for _, existing := range items {
		if existing == item {
			return items
		}
	}
	return append(items, item)
}

// record stores the current plan mapping on the turn trace.
func (p *acpInputPlan) record(trace *protocol.Turn) {
	if p == nil || trace == nil {
		return
	}
	trace.SetInputPlan(p.blocks, p.attachments)
}

// segmentRecords builds the per-segment mapping from prompt metadata.
func (p *acpInputPlan) segmentRecords(prompts []acpPiece) []protocol.SegmentRecord {
	segs := make([]protocol.SegmentRecord, len(prompts))
	for i, prompt := range prompts {
		segs[i] = protocol.SegmentRecord{
			Index: i + 1, Total: len(prompts),
			Refs: append([]string(nil), prompt.refs...), AttachmentRefs: append([]string(nil), prompt.attachmentRefs...),
			ToolRefs: append([]string(nil), prompt.toolRefs...), Bytes: len(prompt.text),
		}
	}
	return segs
}

// applySegments reconciles block/attachment dispositions and segment indices
// with the segments that were actually built and sent.
func (p *acpInputPlan) applySegments(segments []protocol.SegmentRecord, historyCovered int) {
	if p == nil {
		return
	}
	refSegment := map[string]int{}
	attSegment := map[string]int{}
	for _, seg := range segments {
		for _, ref := range seg.Refs {
			if _, ok := refSegment[ref]; !ok {
				refSegment[ref] = seg.Index
			}
		}
		for _, ref := range seg.AttachmentRefs {
			if _, ok := attSegment[ref]; !ok {
				attSegment[ref] = seg.Index
			}
		}
	}
	for i := range p.blocks {
		b := &p.blocks[i]
		if _, sent := refSegment[b.Ref]; sent {
			b.Disposition = "sent"
		} else if b.Order <= historyCovered {
			b.Disposition = "history_reused"
		} else if b.Disposition == "" {
			b.Disposition = "omitted"
		}
	}
	for i := range p.attachments {
		a := &p.attachments[i]
		if a.Disposition == "omitted" {
			continue
		}
		if seg, ok := attSegment[a.Ref]; ok {
			a.Disposition = "planned"
			a.Segment = seg
		} else if ownerOrder := p.ownershipBlockOrder(i); ownerOrder > 0 && ownerOrder <= historyCovered {
			a.Disposition = "history_reused"
			a.Segment = 0
		} else {
			a.Disposition = "omitted"
			if a.Reason == "" {
				a.Reason = "not_sent"
			}
		}
	}
}

// ownershipBlockOrder returns the 1-based input block order that owns the
// attachment at index i, whether it belongs to a message or a tool result.
func (p *acpInputPlan) ownershipBlockOrder(i int) int {
	if i < 0 || i >= len(p.attContentIdx) {
		return 0
	}
	owner := p.attachments[i].Ownership
	if !strings.HasPrefix(owner, "message:") && !strings.HasPrefix(owner, "tool_result:") {
		return 0
	}
	return p.attContentIdx[i] + 1
}

// markDelivered marks the attachments of one segment as delivered after that
// segment reached a normal terminal state; other dispositions stay as planned.
func (p *acpInputPlan) markDelivered(segment protocol.SegmentRecord, delivered bool, reason string) {
	if p == nil {
		return
	}
	refs := map[string]bool{}
	for _, ref := range segment.AttachmentRefs {
		refs[ref] = true
	}
	for i := range p.attachments {
		a := &p.attachments[i]
		if !refs[a.Ref] {
			continue
		}
		if delivered {
			a.Disposition = "delivered"
			a.Segment = segment.Index
			a.Reason = ""
		} else if a.Disposition != "omitted" {
			a.Disposition = "not_delivered"
			a.Segment = segment.Index
			a.Reason = reason
		}
	}
}

// markUnsent marks blocks and attachments belonging to segments at or after
// firstSegment as not sent, after an earlier segment failed and the remaining
// context was discarded.
func (p *acpInputPlan) markUnsent(segments []protocol.SegmentRecord, firstSegment int, reason string) {
	if p == nil || firstSegment <= 0 {
		return
	}
	sentRefs := map[string]bool{}
	for _, seg := range segments {
		if seg.Index >= firstSegment {
			continue
		}
		for _, ref := range seg.Refs {
			sentRefs[ref] = true
		}
		for _, ref := range seg.AttachmentRefs {
			sentRefs[ref] = true
		}
	}
	for i := range p.blocks {
		b := &p.blocks[i]
		if !sentRefs[b.Ref] && b.Disposition == "sent" {
			b.Disposition = "not_sent"
		}
	}
	for i := range p.attachments {
		a := &p.attachments[i]
		if a.Segment < firstSegment {
			continue
		}
		if a.Disposition == "planned" || a.Disposition == "sent" {
			a.Disposition = "not_delivered"
			if a.Reason == "" {
				a.Reason = reason
			}
		}
	}
}

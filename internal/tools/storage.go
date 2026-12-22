package tools

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type volumeAttachments struct {
	loaded bool
	items  []storagev1.VolumeAttachment
	more   bool
	err    error
}

func (d *Deps) boundVolumeEvidence(ctx context.Context, r *report, pvc *corev1.PersistentVolumeClaim, class string, attachments *volumeAttachments) []string {
	name := pvc.Spec.VolumeName
	if name == "" {
		r.add(sevError, "Bound claim %s has no volume name", pvc.Name)
		return nil
	}
	pv, err := d.Clients.Typed.CoreV1().PersistentVolumes().Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		r.add(sevError, "Bound claim %s references missing PV %s", pvc.Name, name)
		return nil
	}
	if err != nil {
		return []string{"PV " + name + ": not checked (" + shortErr(err) + ")"}
	}
	ref := pv.Spec.ClaimRef
	if ref == nil || ref.Namespace != pvc.Namespace || ref.Name != pvc.Name || (ref.UID != "" && ref.UID != pvc.UID) {
		r.add(sevError, "PV %s does not point back to claim %s", name, pvc.Name)
		return nil
	}
	var lines []string
	capacity := pv.Spec.Capacity[corev1.ResourceStorage]
	lines = append(lines, fmt.Sprintf("PV %s: phase %s, capacity %s", name, pv.Status.Phase, capacity.String()))
	if class != "" {
		sc, err := d.Clients.Typed.StorageV1().StorageClasses().Get(ctx, class, metav1.GetOptions{})
		if err != nil {
			lines = append(lines, "StorageClass "+class+": not checked ("+shortErr(err)+")")
		} else {
			lines = append(lines, fmt.Sprintf("StorageClass %s: provisioner %s", class, sc.Provisioner))
		}
	}
	if pv.Spec.CSI == nil {
		return lines
	}
	lines = append(lines, "CSI driver: "+pv.Spec.CSI.Driver)
	if !attachments.loaded {
		attachments.loaded = true
		list, err := d.Clients.Typed.StorageV1().VolumeAttachments().List(ctx, metav1.ListOptions{Limit: 200})
		attachments.err = err
		if err == nil {
			attachments.items, attachments.more = list.Items, list.Continue != ""
		}
	}
	if attachments.err != nil {
		return append(lines, "VolumeAttachments: not checked ("+shortErr(attachments.err)+")")
	}
	for i := range attachments.items {
		attachment := &attachments.items[i]
		source := attachment.Spec.Source.PersistentVolumeName
		if source == nil || *source != name {
			continue
		}
		lines = append(lines, fmt.Sprintf("VolumeAttachment %s: node %s, attached=%t", attachment.Name, attachment.Spec.NodeName, attachment.Status.Attached))
		if e := attachment.Status.AttachError; e != nil && !attachment.Status.Attached {
			r.add(sevError, "CSI attachment of PV %s to node %s failed: %s", name, attachment.Spec.NodeName, oneLine(e.Message, 200))
		}
	}
	if attachments.more {
		lines = append(lines, "VolumeAttachments: partial result (checked the first 200 cluster-wide records)")
	}
	return lines
}

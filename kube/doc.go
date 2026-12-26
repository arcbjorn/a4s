// Package kube converts between a4s goals and Kubernetes objects, in both directions.
//
// It is a translator at the edge and no part of the control plane: the server, the kernel
// and the nodes do not know it. See docs/kubernetes.md for what becomes what, and decision
// record 0007 for why it is here.
//
// Three rules hold everywhere in it.
//
// Nothing is dropped silently. The objects are read with the types that Kubernetes
// publishes, and whoever reads a field empties it. What is left over at the end is
// something that nobody has read, and it is refused by its path. A field that a later
// version of Kubernetes adds is refused in the same way, without anybody having to think
// of it here.
//
// What is said on one side only has one owner. A goal that was made from objects keeps
// them, and objects that were made from a goal keep that goal. The way back changes what
// has changed in the one that is kept, and does not write it anew.
//
// The way back is checked. What comes out is converted once more, and has to say what it
// was meant to. If it does not, there is an error and no output.
package kube

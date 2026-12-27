package v1

type TaintEffect string

type Taint struct {
	Key    string
	Value  string
	Effect TaintEffect
}

type NodeSpec struct{ Taints []Taint }

type ObjectMeta struct {
	Labels     map[string]string
	Finalizers []string
}

type Node struct {
	ObjectMeta
	Spec NodeSpec
}

func (n *Node) DeepCopy() *Node { c := *n; return &c }

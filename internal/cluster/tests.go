package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/MaterializeInc/self-managed-preflight/internal/evaluate"
	"github.com/MaterializeInc/self-managed-preflight/internal/probe"
)

const slack = 15 * time.Minute // added to every pod's deadline, for start-up and cleanup

func each(nodes []evaluate.Node, f func(i int, n *evaluate.Node)) {
	var wg sync.WaitGroup
	for i := range nodes {
		wg.Add(1)
		go func() { defer wg.Done(); f(i, &nodes[i]) }()
	}
	wg.Wait()
}

// Inspect looks at every node, and tests access to the database, the object
// store and any sources from each one.
func (k *Client) Inspect(ctx context.Context, nodes []evaluate.Node) {
	each(nodes, func(i int, n *evaluate.Node) {
		f := &probe.NodeFacts{}
		if err := k.run(ctx, podOpts{name: fmt.Sprintf("node-%d", i), node: n.Name, args: []string{"node"}, deadline: slack}, f); err != nil {
			n.Why = err.Error()
			return
		}
		n.Facts = f
	})
}

// Images pulls every image on every node.
func (k *Client) Images(ctx context.Context, nodes []evaluate.Node, images []string) {
	each(nodes, func(i int, n *evaluate.Node) {
		if len(images) == 0 {
			n.ImageWhy = "no Materialize version was given, so there is no image list"
			return
		}
		var cs []corev1.Container
		// They do nothing, but many policies and quotas want both set.
		res := corev1.ResourceList{}
		for name, v := range map[corev1.ResourceName]string{corev1.ResourceCPU: k.cfg.Run.Probe.ImagePullCPU, corev1.ResourceMemory: k.cfg.Run.Probe.ImagePullMemory} {
			if v == "" {
				continue
			}
			q, err := resource.ParseQuantity(v)
			if err != nil {
				n.ImageWhy = fmt.Sprintf("run.probe: %q is not a Kubernetes quantity", v)
				return
			}
			res[name] = q
		}
		for j, im := range images {
			sc := locked()
			// Always asks the registry, so a copy left on the node cannot hide a
			// registry that does not work. Whether the command runs is irrelevant.
			cs = append(cs, corev1.Container{Name: fmt.Sprintf("image-%d", j), Image: im, Command: []string{"/bin/true"}, ImagePullPolicy: corev1.PullAlways, SecurityContext: sc,
				Resources: corev1.ResourceRequirements{Requests: res, Limits: res}})
		}
		p := k.basePod(fmt.Sprintf("images-%d", i), n.Name, cs)
		p.Spec.TerminationGracePeriodSeconds = ptr(int64(1))
		if _, err := k.cs.CoreV1().Pods(k.Namespace).Create(ctx, p, metav1.CreateOptions{}); err != nil {
			n.ImageWhy = err.Error()
			return
		}
		defer k.remove(p, false)
		done, errs := map[string]bool{}, map[string]string{}
		limit := time.Now().Add(time.Duration(k.cfg.Run.ImagePullTimeoutSeconds) * time.Second)
		why := ""
		for len(done) < len(images) && time.Now().Before(limit) && ctx.Err() == nil {
			time.Sleep(poll)
			cur, err := k.cs.CoreV1().Pods(k.Namespace).Get(ctx, p.Name, metav1.GetOptions{})
			if err != nil {
				continue
			}
			if len(cur.Status.ContainerStatuses) == 0 {
				why = problem(cur)
			}
			for _, s := range cur.Status.ContainerStatuses {
				at, ok := indexOf(s.Name)
				if !ok || at >= len(images) {
					continue // added by the cluster
				}
				im := images[at]
				w := s.State.Waiting
				switch {
				case w == nil:
					done[im] = true
				case w.Reason == "ErrImagePull" || w.Reason == "RegistryUnavailable":
					errs[im] = w.Message
				case w.Reason == "ImagePullBackOff" || w.Reason == "InvalidImageName" || w.Reason == "ErrImageNeverPull":
					if errs[im] == "" {
						errs[im] = w.Message
					}
					done[im] = true
				case w.Reason != "ContainerCreating" && w.Reason != "PodInitializing":
					done[im] = true // it got past the pull
					delete(errs, im)
				}
				if w == nil {
					delete(errs, im)
				}
			}
		}
		if len(done) == 0 {
			if why == "" {
				why = "the test pod did not start in time"
			}
			n.ImageWhy = why
			return
		}
		for _, im := range images {
			x := evaluate.Image{Ref: im, OK: done[im] && errs[im] == "", Error: errs[im]}
			if !done[im] && x.Error == "" {
				x.Error = "the pull did not finish in time"
			}
			n.Images = append(n.Images, x)
		}
	})
}

func indexOf(name string) (i int, ok bool) {
	s, ok := strings.CutPrefix(name, "image-")
	i, err := strconv.Atoi(s)
	return i, ok && err == nil && i >= 0
}

// Network tests every ordered pair of nodes. Nodes take turns, so that one
// transfer does not slow another.
func (k *Client) Network(ctx context.Context, nodes []evaluate.Node) {
	if len(nodes) < 2 {
		return
	}
	peers := make([]probe.Peer, len(nodes))
	servers := make([]*corev1.Pod, len(nodes))
	each(nodes, func(i int, n *evaluate.Node) {
		p, err := k.pod(podOpts{name: fmt.Sprintf("serve-%d", i), node: n.Name, args: []string{"serve"}, deadline: slack + time.Duration(len(nodes))*2*time.Minute})
		if err == nil {
			servers[i] = p
			var cur *corev1.Pod
			cur, err = k.start(ctx, p)
			if err == nil && cur.Status.PodIP == "" {
				err = errors.New("the test pod got no address")
			}
			if err == nil {
				peers[i] = probe.Peer{Node: n.Name, IP: cur.Status.PodIP}
				return
			}
		}
		n.PeersWhy = err.Error()
	})
	defer func() {
		for _, p := range servers {
			if p != nil {
				k.remove(p, false)
			}
		}
	}()
	time.Sleep(3 * poll) // let network policy and routes settle
	for i := range nodes {
		n := &nodes[i]
		if ctx.Err() != nil {
			n.PeersWhy = "the run was interrupted"
			continue
		}
		var to []probe.Peer
		for d := 1; d < len(nodes); d++ { // starts with the next node, which also gets the transfer test
			if p := peers[(i+d)%len(nodes)]; p.IP != "" {
				to = append(to, p)
			}
		}
		if len(to) == 0 {
			n.PeersWhy = "no other node could run a test pod"
			continue
		}
		b, _ := json.Marshal(to)
		if err := k.run(ctx, podOpts{name: fmt.Sprintf("peers-%d", i), node: n.Name, args: []string{"peers", string(b), to[0].Node}, deadline: slack}, &n.Peers); err != nil {
			n.PeersWhy = err.Error()
		}
	}
}

// Swap measures the swap disk of every node at the same time.
func (k *Client) Swap(ctx context.Context, nodes []evaluate.Node) {
	run := k.cfg.Run.Swap
	each(nodes, func(i int, n *evaluate.Node) {
		if run.Method == "off" {
			n.SwapWhy = "run.swap.method is off"
			return
		}
		o := podOpts{name: fmt.Sprintf("swap-%d", i), node: n.Name, args: []string{"swap"}, deadline: slack + time.Duration(run.DurationSeconds)*time.Second}
		if run.Method == "path" {
			o.hostPath = run.Path
		} else {
			// Kubernetes allows swap in proportion to the memory request, and
			// the test has to outgrow the limit before anything is swapped.
			o.memRequest, o.memLimit = "512Mi", "640Mi"
		}
		s := &probe.SwapResult{}
		if err := k.run(ctx, o, s); err != nil {
			n.SwapWhy = err.Error()
			return
		}
		n.Swap = s
	})
}

func (k *Client) Database(ctx context.Context, node string) (*probe.DBResult, error) {
	d := k.cfg.Run.Database
	out := &probe.DBResult{}
	err := k.run(ctx, podOpts{name: "database", node: node, args: []string{"database"}, deadline: slack + time.Duration(d.DurationSeconds+4*d.RampSeconds)*time.Second}, out)
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (k *Client) ObjectStore(ctx context.Context, node string) (*probe.S3Result, error) {
	out := &probe.S3Result{}
	err := k.run(ctx, podOpts{name: "object-store", node: node, args: []string{"object-store"}, deadline: 2*slack + time.Duration(k.cfg.Run.ObjectStorage.DurationSeconds)*time.Second}, out)
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (k *Client) Throughput(ctx context.Context, nodes []evaluate.Node) ([]*probe.ThroughputResult, string) {
	r := k.cfg.Run.ObjectStorage
	nodes = nodes[:min(len(nodes), r.ThroughputClients)]
	out := make([]*probe.ThroughputResult, len(nodes))
	var mu sync.Mutex
	var why []string
	at := time.Now().Add(20 * time.Second).UTC().Format(time.RFC3339Nano)
	each(nodes, func(i int, n *evaluate.Node) {
		t := &probe.ThroughputResult{}
		if err := k.run(ctx, podOpts{name: fmt.Sprintf("throughput-%d", i), node: n.Name, args: []string{"throughput", fmt.Sprint(i), fmt.Sprint(len(nodes)), at}, deadline: slack + time.Duration(3*r.ThroughputSeconds)*time.Second}, t); err != nil {
			mu.Lock()
			why = append(why, n.Name+": "+err.Error())
			mu.Unlock()
			return
		}
		out[i] = t
	})
	return out, strings.Join(why, "; ")
}

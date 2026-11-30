/*
Copyright 2026 The Rook Authors. All rights reserved.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package leakguard

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coreos/pkg/capnslog"
	rookclient "github.com/rook/rook/pkg/client/clientset/versioned"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	coreinformers "k8s.io/client-go/informers/core/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
)

var logger = capnslog.NewPackageLogger("github.com/rook/rook", "leakguard")

// maxFollowerErrors bounds the errors a Follower keeps; the rest are counted.
const maxFollowerErrors = 10

const (
	// defaultSyncTimeout bounds how long Watch waits for the objects already
	// in a namespace to be listed.
	defaultSyncTimeout = 2 * time.Minute
	// defaultStreamEndGrace bounds how long follow waits, once the stream of a
	// running instance ends, for the pod status to show the instance stopped.
	defaultStreamEndGrace = 30 * time.Second
	streamEndPoll         = time.Second
	// defaultCephKindPoll is how often a Ceph kind whose CRD is not installed
	// is probed again.
	defaultCephKindPoll = 5 * time.Second
)

// Follower copies the log of every container in the watched namespaces to
// <dir>/logs/<namespace>_<pod>_<uid>_<container>_<restartCount>.log. Each
// container instance is followed from the moment it is first seen running or
// terminated until its stream ends, so the log of a pod deleted mid-test is
// kept.
//
// It also records the fields of each pod that specFields renders in
// <dir>/specs/<namespace>_<pod>_<uid>.txt, and the data of each ConfigMap,
// the message of each Event and the status of each Ceph custom resource in
// <dir>/snapshots/<namespace>_<kind>_<name>.txt, appending the fields each
// update of the object adds; the file of a deleted object is kept. It keeps
// in memory every Secret value it sees in the watched namespaces.
type Follower struct {
	cs   kubernetes.Interface
	rcs  rookclient.Interface
	dir  string
	logf func(format string, args ...any)

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	syncTimeout    time.Duration
	streamEndGrace time.Duration
	cephKindPoll   time.Duration

	mu         sync.Mutex
	stopped    bool
	namespaces map[string]bool
	followed   map[followKey]bool
	// written holds the fields appended so far to each capture file, by its
	// path relative to dir.
	written  map[string]map[string]bool
	secrets  map[Secret]bool
	opened   int
	releases []func() bool
	errs     []error
	dropped  int
}

type followKey struct {
	uid       types.UID
	namespace string
	pod       string
	container string
	restarts  int32
}

// NewFollower returns a Follower that reads the cluster through cs and rcs
// and captures into dir.
func NewFollower(cs kubernetes.Interface, rcs rookclient.Interface, dir string) *Follower {
	ctx, cancel := context.WithCancel(context.Background())
	return &Follower{
		cs:             cs,
		rcs:            rcs,
		dir:            dir,
		logf:           logger.Warningf,
		ctx:            ctx,
		cancel:         cancel,
		syncTimeout:    defaultSyncTimeout,
		streamEndGrace: defaultStreamEndGrace,
		cephKindPoll:   defaultCephKindPoll,
		namespaces:     map[string]bool{},
		followed:       map[followKey]bool{},
		written:        map[string]map[string]bool{},
		secrets:        map[Secret]bool{},
	}
}

// Watch follows the containers of the pods in namespace, collects the values
// of its Secrets, and records its pod specs, ConfigMaps, Events and Ceph
// custom resource status, until ctx is done or Stop is called. It returns
// once the objects already in namespace have been seen, or earlier if ctx is
// done; should they not be listed within the sync timeout, it records an
// error and returns. A namespace that does not exist yet is not an error:
// the objects created in it later are seen. A Ceph kind whose CRD is not
// installed is neither waited for nor an error; it is probed again every
// cephKindPoll and watched once installed. Watching a namespace again, or
// after Stop, does nothing.
func (f *Follower) Watch(ctx context.Context, namespace string) {
	f.mu.Lock()
	if f.stopped || f.namespaces[namespace] {
		f.mu.Unlock()
		return
	}
	f.namespaces[namespace] = true
	nsCtx, cancel := context.WithCancel(f.ctx)
	f.releases = append(f.releases, context.AfterFunc(ctx, cancel))
	f.mu.Unlock()

	syncCtx, cancelSync := context.WithTimeout(nsCtx, f.syncTimeout)
	defer cancelSync()
	installed, missing := f.probeCephKinds(syncCtx, namespace, cephKinds)

	var watches []watched
	var err error
	f.mu.Lock()
	if !f.stopped {
		watches, err = f.watchNamespace(nsCtx, namespace, installed)
		if err == nil && len(missing) > 0 {
			f.wg.Go(func() { f.watchCephKindsOnceInstalled(nsCtx, namespace, missing) })
		}
	}
	f.mu.Unlock()
	if err != nil {
		cancel()
		f.fail(fmt.Errorf("watching namespace %s: %w", namespace, err))
		return
	}
	f.awaitListed(syncCtx, nsCtx, namespace, watches)
}

// watched is a running informer, named by what it lists.
type watched struct {
	what   string
	synced cache.InformerSynced
}

// watchNamespace runs informers on the pods, Secrets, ConfigMaps and Events
// of namespace, and on its resources of each of kinds, until ctx is done;
// f.mu must be held.
func (f *Follower) watchNamespace(ctx context.Context, namespace string, kinds []cephKind) ([]watched, error) {
	var watches []watched
	for _, w := range []struct {
		what     string
		informer cache.SharedIndexInformer
		seen     func(any)
	}{
		{"pods", coreinformers.NewPodInformer(f.cs, namespace, 0, cache.Indexers{}), func(obj any) { f.podSeen(ctx, obj) }},
		{"Secrets", coreinformers.NewSecretInformer(f.cs, namespace, 0, cache.Indexers{}), f.secretSeen},
		{"ConfigMaps", coreinformers.NewConfigMapInformer(f.cs, namespace, 0, cache.Indexers{}), recorder(f, "ConfigMap", configMapFields)},
		{"Events", coreinformers.NewEventInformer(f.cs, namespace, 0, cache.Indexers{}), recorder(f, "Event", eventFields)},
	} {
		synced, err := f.run(ctx, w.informer, w.seen)
		if err != nil {
			return nil, err
		}
		watches = append(watches, watched{what: w.what, synced: synced})
	}
	ceph, err := f.watchCephKinds(ctx, namespace, kinds)
	return append(watches, ceph...), err
}

// run runs informer until ctx is done, handing seen each object it adds or
// updates; f.mu must be held.
func (f *Follower) run(ctx context.Context, informer cache.SharedIndexInformer, seen func(any)) (cache.InformerSynced, error) {
	registration, err := informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    seen,
		UpdateFunc: func(_, obj any) { seen(obj) },
	})
	if err != nil {
		return nil, err
	}
	f.wg.Go(func() { informer.RunWithContext(ctx) })
	return registration.HasSynced, nil
}

// awaitListed waits until watches, which run until ctx is done, have listed
// the objects of namespace. Should syncCtx be done first and ctx not, it
// records an error naming those that have not.
func (f *Follower) awaitListed(syncCtx, ctx context.Context, namespace string, watches []watched) {
	synced := make([]cache.InformerSynced, 0, len(watches))
	for _, w := range watches {
		synced = append(synced, w.synced)
	}
	if cache.WaitForCacheSync(syncCtx.Done(), synced...) || ctx.Err() != nil {
		return
	}
	var unlisted []string
	for _, w := range watches {
		if !w.synced() {
			unlisted = append(unlisted, w.what)
		}
	}
	if len(unlisted) == 0 {
		// The deadline passed between two of WaitForCacheSync's polls,
		// after the last watch had listed.
		return
	}
	f.fail(fmt.Errorf("watching namespace %s: its %s were not listed within %s", namespace, strings.Join(unlisted, ", "), f.syncTimeout))
}

func (f *Follower) secretSeen(obj any) {
	secret, ok := obj.(*corev1.Secret)
	if !ok {
		return
	}
	values := kubernetesSecretValues(secret)
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, v := range values {
		f.secrets[v] = true
	}
}

// Secrets returns each value kubernetesSecretValues found in a Secret of a
// watched namespace, once, ordered by Name and then by value. A value is kept
// after its Secret changes or is deleted.
func (f *Follower) Secrets() []Secret {
	f.mu.Lock()
	secrets := slices.Collect(maps.Keys(f.secrets))
	f.mu.Unlock()
	slices.SortFunc(secrets, func(a, b Secret) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.Value, b.Value))
	})
	return secrets
}

// Started returns the number of container log streams ever opened.
func (f *Follower) Started() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.opened
}

// Err joins the errors met so far that were not caused by Stop or by a pod
// going away: failures to watch a namespace, to open or copy a log stream,
// or to write a capture file. None of them carries log content.
func (f *Follower) Err() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	errs := slices.Clone(f.errs)
	if f.dropped > 0 {
		errs = append(errs, fmt.Errorf("%d more follower errors", f.dropped))
	}
	return errors.Join(errs...)
}

func (f *Follower) fail(err error) {
	f.logf("leak guard: %v", err)
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.errs) < maxFollowerErrors {
		f.errs = append(f.errs, err)
	} else {
		f.dropped++
	}
}

// Stop ends every watch and log stream and waits for them, after which no
// capture file is written.
func (f *Follower) Stop() {
	f.mu.Lock()
	f.stopped = true
	releases := f.releases
	f.releases = nil
	f.mu.Unlock()

	for _, release := range releases {
		release()
	}
	f.cancel()
	f.wg.Wait()
}

func (f *Follower) podSeen(ctx context.Context, obj any) {
	pod, ok := obj.(*corev1.Pod)
	if !ok {
		return
	}
	f.captureSpec(pod)
	for _, statuses := range [][]corev1.ContainerStatus{
		pod.Status.InitContainerStatuses,
		pod.Status.ContainerStatuses,
		pod.Status.EphemeralContainerStatuses,
	} {
		for _, s := range statuses {
			key := followKey{
				uid:       pod.UID,
				namespace: pod.Namespace,
				pod:       pod.Name,
				container: s.Name,
				restarts:  s.RestartCount,
			}
			switch {
			case s.State.Running != nil || s.State.Terminated != nil:
				f.start(ctx, key)
			case s.State.Waiting != nil && s.LastTerminationState.Terminated != nil:
				// In a restart backoff the kubelet reports the instance that
				// exited last under RestartCount, with its state moved to
				// LastTerminationState: it is what a Previous fetch returns.
				f.mu.Lock()
				f.launch(ctx, key, true)
				f.mu.Unlock()
			}
		}
	}
}

// captureSpec appends to the spec file of pod each field of specFields that
// the file does not hold yet.
func (f *Follower) captureSpec(pod *corev1.Pod) {
	name := fmt.Sprintf("%s_%s_%s.txt", pod.Namespace, pod.Name, pod.UID)
	if err := f.appendNew(filepath.Join("specs", name), specFields(pod)); err != nil {
		f.fail(fmt.Errorf("writing the spec of pod %s/%s: %w", pod.Namespace, pod.Name, err))
	}
}

// appendNew appends to the capture file rel, a path relative to the capture
// directory, each of fs that was never appended to it, unless the follower is
// stopped.
func (f *Follower) appendNew(rel string, fs fields) error {
	f.mu.Lock()
	if f.stopped {
		f.mu.Unlock()
		return nil
	}
	held := f.written[rel]
	if held == nil {
		held = map[string]bool{}
		f.written[rel] = held
	}
	var add fields
	for _, field := range fs {
		if !held[field] {
			held[field] = true
			add = append(add, field)
		}
	}
	f.mu.Unlock()
	if len(add) == 0 {
		return nil
	}

	path := filepath.Join(f.dir, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	_, err = file.WriteString(strings.Join(add, ""))
	return errors.Join(err, file.Close())
}

// specFields renders the annotation values of pod and, for each of its
// containers, the command and args elements, the literal env values, and the
// exec command elements and HTTP header values of its probes and lifecycle
// hooks.
func specFields(pod *corev1.Pod) fields {
	var fs fields
	for _, key := range slices.Sorted(maps.Keys(pod.Annotations)) {
		writeField(&fs, "metadata.annotations."+key, pod.Annotations[key])
	}
	writeContainers(&fs, "initContainers", pod.Spec.InitContainers)
	writeContainers(&fs, "containers", pod.Spec.Containers)
	ephemeral := make([]corev1.Container, 0, len(pod.Spec.EphemeralContainers))
	for _, c := range pod.Spec.EphemeralContainers {
		ephemeral = append(ephemeral, corev1.Container(c.EphemeralContainerCommon))
	}
	writeContainers(&fs, "ephemeralContainers", ephemeral)
	return fs
}

func writeContainers(fs *fields, kind string, containers []corev1.Container) {
	for _, c := range containers {
		prefix := kind + "." + c.Name + "."
		writeList(fs, prefix+"command", c.Command)
		writeList(fs, prefix+"args", c.Args)
		for _, e := range c.Env {
			if e.ValueFrom == nil {
				writeField(fs, prefix+"env."+e.Name, e.Value)
			}
		}
		for _, p := range []struct {
			name  string
			probe *corev1.Probe
		}{{"livenessProbe", c.LivenessProbe}, {"readinessProbe", c.ReadinessProbe}, {"startupProbe", c.StartupProbe}} {
			if p.probe != nil {
				writeHandler(fs, prefix+p.name, p.probe.Exec, p.probe.HTTPGet)
			}
		}
		if c.Lifecycle == nil {
			continue
		}
		for _, h := range []struct {
			name    string
			handler *corev1.LifecycleHandler
		}{{"lifecycle.postStart", c.Lifecycle.PostStart}, {"lifecycle.preStop", c.Lifecycle.PreStop}} {
			if h.handler != nil {
				writeHandler(fs, prefix+h.name, h.handler.Exec, h.handler.HTTPGet)
			}
		}
	}
}

// writeHandler adds the command elements of exec and the header values of
// httpGet, either of which may be nil, under the field name prefix.
func writeHandler(fs *fields, prefix string, exec *corev1.ExecAction, httpGet *corev1.HTTPGetAction) {
	if exec != nil {
		writeList(fs, prefix+".exec.command", exec.Command)
	}
	if httpGet != nil {
		for _, h := range httpGet.HTTPHeaders {
			writeField(fs, prefix+".httpGet.httpHeaders."+h.Name, h.Value)
		}
	}
}

func writeList(fs *fields, name string, values []string) {
	for i, v := range values {
		writeField(fs, fmt.Sprintf("%s[%d]", name, i), v)
	}
}

// start follows the current instance of key's container. The kubelet keeps
// only the instance before the current one, so an instance missed between two
// pod events is fetched once from there and any older one is lost. One race
// it cannot close: a container that crashes and restarts between a pod event
// and the log request is streamed under the earlier restart count, and the
// instance before it is lost.
func (f *Follower) start(ctx context.Context, key followKey) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.launch(ctx, key, false)
	if key.restarts > 0 {
		previous := key
		previous.restarts--
		f.launch(ctx, previous, true)
	}
}

// launch starts follow for key unless it was ever started; f.mu must be held.
func (f *Follower) launch(ctx context.Context, key followKey, previous bool) {
	if f.stopped || f.followed[key] {
		return
	}
	f.followed[key] = true
	f.wg.Go(func() { f.follow(ctx, key, previous) })
}

// follow copies the log of one container instance into its file: the current
// instance is streamed until it ends, the previous one is fetched once.
// Errors never carry log content: they come from the file system or from
// opening and reading the stream, never from its body.
func (f *Follower) follow(ctx context.Context, key followKey, previous bool) {
	instance := "log"
	if previous {
		instance = "previous log"
	}
	what := fmt.Sprintf("the %s of container %q in pod %s/%s", instance, key.container, key.namespace, key.pod)

	logs := filepath.Join(f.dir, "logs")
	if err := os.MkdirAll(logs, 0o700); err != nil {
		f.fail(fmt.Errorf("following %s: %w", what, err))
		return
	}
	name := fmt.Sprintf("%s_%s_%s_%s_%d.log", key.namespace, key.pod, key.uid, key.container, key.restarts)
	file, err := os.OpenFile(filepath.Join(logs, name), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		f.fail(fmt.Errorf("following %s: %w", what, err))
		return
	}
	defer func() {
		if err := file.Close(); err != nil {
			f.fail(fmt.Errorf("closing the file of %s: %w", what, err))
		}
	}()

	opts := &corev1.PodLogOptions{Container: key.container, Follow: !previous, Previous: previous}
	stream, err := f.cs.CoreV1().Pods(key.namespace).GetLogs(key.pod, opts).Stream(ctx)
	if err == nil {
		f.mu.Lock()
		f.opened++
		f.mu.Unlock()
		_, err = io.Copy(file, stream)
		_ = stream.Close()
		if err == nil && !previous && ctx.Err() == nil {
			err = f.awaitStopped(ctx, key)
		}
	}
	if err != nil && ctx.Err() == nil && !f.podGone(ctx, key) {
		f.fail(fmt.Errorf("following %s: %w", what, err))
	}
}

// awaitStopped waits up to the stream end grace for the pod status to show
// that the instance of key no longer runs. The kubelet ends a followed stream
// when the container stops, so one that ends while the instance still runs
// lost the rest of its log.
func (f *Follower) awaitStopped(ctx context.Context, key followKey) error {
	ctx, cancel := context.WithTimeout(ctx, f.streamEndGrace)
	defer cancel()
	ticker := time.NewTicker(streamEndPoll)
	defer ticker.Stop()
	for f.instanceRunning(ctx, key) {
		select {
		case <-ctx.Done():
			return errors.New("the stream ended while the container was still running")
		case <-ticker.C:
		}
	}
	return nil
}

// instanceRunning reports whether the pod status shows the instance of key
// running. A failed read counts as running, so the caller keeps waiting.
func (f *Follower) instanceRunning(ctx context.Context, key followKey) bool {
	pod, err := f.cs.CoreV1().Pods(key.namespace).Get(ctx, key.pod, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false
	}
	if err != nil {
		return true
	}
	if pod.UID != key.uid || pod.DeletionTimestamp != nil {
		return false
	}
	for _, statuses := range [][]corev1.ContainerStatus{
		pod.Status.InitContainerStatuses,
		pod.Status.ContainerStatuses,
		pod.Status.EphemeralContainerStatuses,
	} {
		for _, s := range statuses {
			if s.Name == key.container {
				return s.RestartCount == key.restarts && s.State.Running != nil
			}
		}
	}
	return false
}

// podGone reports whether the pod of key was deleted or is being deleted,
// which ends its log streams with errors that are expected.
func (f *Follower) podGone(ctx context.Context, key followKey) bool {
	pod, err := f.cs.CoreV1().Pods(key.namespace).Get(ctx, key.pod, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return true
	}
	return err == nil && (pod.UID != key.uid || pod.DeletionTimestamp != nil)
}

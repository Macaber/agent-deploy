package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	aiv1alpha1 "github.com/example/workspace-operator/api/v1alpha1"
)

func main() {
	log.Println("Initializing local API Gateway / Mock Server...")

	// Graceful shutdown context (SIGINT/SIGTERM)
	ctx := ctrl.SetupSignalHandler()

	// Fetch standard kubeconfig context
	config, err := ctrl.GetConfig()
	if err != nil {
		log.Fatalf("Failed to load kubeconfig: %v", err)
	}
	// client-go throttles each client to 5 QPS / 10 burst by default. Every
	// create/update/stop/wakeup request goes through this client, and the poll
	// below reads workspace state while the pod starts, so the default cap turns
	// into a process-wide serialization point as soon as concurrency picks up.
	// Raise it the same way the controller manager does (cmd/main.go
	// --kube-api-qps/--kube-api-burst).
	config.QPS = 300
	config.Burst = 600

	// Register our custom Workspace schema in client scheme
	scheme := runtime.NewScheme()
	if err := appsv1.AddToScheme(scheme); err != nil {
		log.Fatalf("Failed to add apps scheme: %v", err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		log.Fatalf("Failed to add core scheme: %v", err)
	}
	if err := aiv1alpha1.AddToScheme(scheme); err != nil {
		log.Fatalf("Failed to add scheme: %v", err)
	}

	// Start the local Workspace informer cache. All listing is served from this
	// in-memory materialized view; the request path never issues a full List
	// against the K8s API Server (Task 4.2).
	workspaceCache, err := startWorkspaceCache(ctx, config, scheme)
	if err != nil {
		log.Fatalf("Failed to start Workspace informer cache: %v", err)
	}
	log.Printf("Local Workspace informer cache ready: %d workspaces materialized", workspaceCache.size())

	// Direct K8s client for writes and point reads only (create/update/stop/
	// wakeup, plus cache-miss fallbacks). Never used for full-list queries.
	k8sClient, err := client.New(config, client.Options{Scheme: scheme})
	if err != nil {
		log.Fatalf("Failed to create K8s client: %v", err)
	}

	mux := buildAPIMux(ctx, k8sClient, workspaceCache)

	port := os.Getenv("PORT")
	if port == "" {
		port = "3000"
	}

	srv := &http.Server{
		Addr:    ":" + port,
		Handler: gzipMiddleware(mux),
		// Keep long create/wakeup polls (up to WORKSPACE_POLL_TIMEOUT) safe
		// while bounding slowloris-style header attacks and idle connections.
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	go func() {
		log.Printf("API Server is running on http://localhost:%s", port)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("Server exited with error: %v", err)
		}
	}()

	<-ctx.Done()
	log.Println("Shutting down API Server...")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Printf("Graceful shutdown failed: %v", err)
	}
	log.Println("API Server stopped")
}

func serveHome(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	// portal.html is a pre-built static bundle (Vite single-file output). It
	// contains JavaScript template literals, so it must NOT be parsed through
	// html/template (which rejects "{{" sequences found in the bundle).
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("ETag", portalETag)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")
	if r.Header.Get("If-None-Match") == portalETag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	_, _ = io.WriteString(w, portalHTML)
}

// workspaceRequest is the shared request body for workspace create/update operations.
type workspaceRequest struct {
	UserID                string                                 `json:"userId"`
	Namespace             string                                 `json:"namespace,omitempty"`
	Image                 string                                 `json:"image,omitempty"`
	Port                  int32                                  `json:"port,omitempty"`
	CPU                   string                                 `json:"cpu,omitempty"`
	Memory                string                                 `json:"memory,omitempty"`
	StorageSize           string                                 `json:"storageSize,omitempty"`
	StorageClass          string                                 `json:"storageClass,omitempty"`
	IdleTimeout           string                                 `json:"idleTimeout,omitempty"`
	Env                   []aiv1alpha1.EnvVar                    `json:"env,omitempty"`
	Command               []string                               `json:"command,omitempty"`
	Cmd                   []string                               `json:"cmd,omitempty"`
	Args                  []string                               `json:"args,omitempty"`
	VolumeMounts          []aiv1alpha1.VolumeMount               `json:"volumeMounts,omitempty"`
	PostStartScript       string                                 `json:"postStartScript,omitempty"`
	HealthPath            string                                 `json:"healthPath,omitempty"`
	RuntimeClassName      *string                                `json:"runtimeClassName,omitempty"`
	SharedVolumeMounts    []aiv1alpha1.SharedVolumeMount         `json:"sharedVolumeMounts,omitempty"`
	ConfigMapVolumeMounts []aiv1alpha1.ConfigMapVolumeMount      `json:"configMapVolumeMounts,omitempty"`
	InitContainers        []aiv1alpha1.InitContainerSpec         `json:"initContainers,omitempty"`
	NetworkPolicy         *aiv1alpha1.WorkspaceNetworkPolicySpec `json:"networkPolicy,omitempty"`
	Async                 bool                                   `json:"async,omitempty"`
}

func buildAPIMux(ctx context.Context, k8sClient client.Client, workspaceCache *workspaceCache) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/", serveHome)
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	// Readiness: /healthz only reports OK once the informer cache has synced.
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		if !workspaceCache.isReady() {
			http.Error(w, "workspace informer cache not synced", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("/api/login", loginHandler)
	mux.HandleFunc("/api/logout", logoutHandler)
	mux.HandleFunc("/api/auth/check", authCheckHandler)
	mux.HandleFunc("/api/egress/config", egressConfigHandler(k8sClient))
	mux.HandleFunc("/api/egress/status", egressStatusHandler(k8sClient))
	mux.HandleFunc("/api/oss/status", ossStatusHandler())
	mux.HandleFunc("/api/oss/probe", ossProbeHandler())
	mux.HandleFunc("/api/oss/workspaces/diagnose", ossDiagnoseHandler())
	mux.HandleFunc("/api/oss/orphans/cleanup", ossOrphanCleanupHandler())
	// The workspace APIs are intentionally public and do not require the
	// session cookie issued by /api/login.
	mux.HandleFunc("/api/workspaces", workspaceRouter(k8sClient, workspaceCache))
	mux.HandleFunc("/api/workspaces/stats", workspaceStatsHandler(workspaceCache))
	mux.HandleFunc("/api/workspaces/status", workspaceStatusHandler(k8sClient, workspaceCache))
	mux.HandleFunc("/api/workspaces/events", workspaceEventsHandler(workspaceCache))
	mux.HandleFunc("/api/workspaces/export-oa", exportOAHandler(workspaceCache))
	mux.HandleFunc("/api/workspaces/stop", stopWorkspaceHandler(k8sClient))
	mux.HandleFunc("/api/workspaces/wakeup", wakeupWorkspaceHandler(k8sClient, workspaceCache))
	mux.HandleFunc("/api/workspaces/batch-restart", batchRestartHandler(ctx, k8sClient, workspaceCache))
	return mux
}

// workspaceItem is the JSON response type for listing workspaces.
type workspaceItem struct {
	UserID    string       `json:"userId"`
	Name      string       `json:"name"`
	Namespace string       `json:"namespace,omitempty"`
	OA        string       `json:"oa,omitempty"`
	Phase     string       `json:"phase"`
	URL       string       `json:"url"`
	Image     string       `json:"image"`
	CPU       string       `json:"cpu"`
	Memory    string       `json:"memory"`
	StartedAt *metav1.Time `json:"startedAt,omitempty"`
	// Endpoint and HealthPath feed the create/wakeup readiness probe (see
	// pollWorkspaceRunning). They are internal to the API server and deliberately
	// excluded from the JSON contract so the list/get responses stay unchanged.
	Endpoint   string `json:"-"`
	HealthPath string `json:"-"`
}

// getOAValue extracts the OA value from environment variables if present.
func getOAValue(envs []aiv1alpha1.EnvVar) string {
	for _, env := range envs {
		if strings.EqualFold(env.Name, "OA") && strings.TrimSpace(env.Value) != "" {
			return strings.TrimSpace(env.Value)
		}
	}
	return ""
}

// getOAFromWorkspace returns the OA value from Workspace labels or environment variables.
func getOAFromWorkspace(ws *aiv1alpha1.Workspace) string {
	if ws.Labels != nil && ws.Labels["oa"] != "" {
		return ws.Labels["oa"]
	}
	return getOAValue(ws.Spec.Runtime.Env)
}

// workspaceRouter dispatches /api/workspaces requests to the appropriate handler by HTTP method.
func workspaceRouter(c client.Client, wc *workspaceCache) http.HandlerFunc {
	listHandler := listWorkspacesHandler(wc)
	getHandler := getWorkspaceHandlerWithCache(c, wc)
	createHandler := createOrUpdateWorkspaceHandler(c, wc)

	return func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			if r.URL.Query().Get("userId") == "" {
				listHandler.ServeHTTP(w, r)
			} else {
				getHandler.ServeHTTP(w, r)
			}
		case http.MethodPost:
			createHandler.ServeHTTP(w, r)
		default:
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		}
	}
}

// workspaceListResponse is the paginated JSON envelope for GET /api/workspaces
// when page/pageSize query params are present.
type workspaceListResponse struct {
	Items      []workspaceItem `json:"items"`
	Total      int             `json:"total"`
	Page       int             `json:"page"`
	PageSize   int             `json:"pageSize"`
	TotalPages int             `json:"totalPages"`
}

const (
	// defaultListPageSize applies when pageSize is omitted while paginating.
	defaultListPageSize = 50
	// fallbackMaxListPageSize caps pageSize when the env override is unset.
	fallbackMaxListPageSize = 200
	// maxListPage bounds `page` so that (page-1)*pageSize can never overflow
	// the int used for the slice window, and so that an obviously bogus page
	// number is rejected with 400 instead of being echoed back in the envelope.
	maxListPage = 1 << 30
)

// listMaxPageSize caps pageSize to protect the server from oversized pages.
// Tunable via WORKSPACE_LIST_MAX_PAGE_SIZE; evaluated once at startup.
var listMaxPageSize = envMaxListPageSize()

func envMaxListPageSize() int {
	if raw := os.Getenv("WORKSPACE_LIST_MAX_PAGE_SIZE"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			return n
		}
		log.Printf("Invalid WORKSPACE_LIST_MAX_PAGE_SIZE %q, using default %d", raw, fallbackMaxListPageSize)
	}
	return fallbackMaxListPageSize
}

// parsePagination parses the page/pageSize query params. When neither is set,
// pagination is disabled (pageSize=0) and the legacy full-list response shape
// (bare JSON array) is preserved for existing consumers.
func parsePagination(q map[string][]string) (page, pageSize int, paginated bool, err error) {
	pageRaw, sizeRaw := q["page"], q["pageSize"]
	first := func(vals []string) string {
		if len(vals) == 0 {
			return ""
		}
		return vals[0]
	}
	pageStr, sizeStr := first(pageRaw), first(sizeRaw)
	if pageStr == "" && sizeStr == "" {
		return 1, 0, false, nil
	}

	page = 1
	if pageStr != "" {
		// The upper bound is required: without it (page-1)*pageSize overflows to
		// a negative int64 and the handler then slices offsets[start:end] with a
		// negative start, panicking (and resetting the connection) on a request
		// any client can send.
		if page, err = strconv.Atoi(pageStr); err != nil || page < 1 || page > maxListPage {
			return 0, 0, false, fmt.Errorf("invalid page param %q: must be an integer between 1 and %d", pageStr, maxListPage)
		}
	}
	pageSize = defaultListPageSize
	if sizeStr != "" {
		if pageSize, err = strconv.Atoi(sizeStr); err != nil || pageSize < 1 {
			return 0, 0, false, fmt.Errorf("invalid pageSize param %q: must be a positive integer", sizeStr)
		}
		if pageSize > listMaxPageSize {
			pageSize = listMaxPageSize
		}
	}
	return page, pageSize, true, nil
}

// listWorkspacesHandler handles GET /api/workspaces (without userId).
//
// All data is served from the local informer materialized view (workspaceCache)
// — no K8s API Server round-trip, no full unpaginated API-server List.
//
// Query params:
//   - page, pageSize: when either is present the response is a paginated
//     envelope {"items","total","page","pageSize","totalPages"}; pageSize is
//     capped by WORKSPACE_LIST_MAX_PAGE_SIZE (default 200, omitted pageSize
//     defaults to 50).
//   - namespace: filter by namespace ("all"/"*"/"_all" = every namespace).
//   - owner: filter by spec.owner (workspace user ID).
//   - oa: filter by the effective OA (workspace `oa` label, falling back to
//     the OA env var).
//
// Backward compatibility: with no page/pageSize params the response keeps the
// legacy bare JSON array shape. The unfiltered variant is pre-encoded by the
// cache and written verbatim.
func listWorkspacesHandler(wc *workspaceCache) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		namespace := q.Get("namespace")
		owner := strings.TrimSpace(q.Get("owner"))
		oa := strings.TrimSpace(q.Get("oa"))
		filter := q.Get("filter")
		if filter == "" {
			filter = q.Get("phase")
		}
		filter = normalizePhaseFilter(filter)
		search := strings.TrimSpace(q.Get("search"))

		page, pageSize, paginated, err := parsePagination(q)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		snap := wc.snapshot()

		w.Header().Set("Content-Type", "application/json")

		// Legacy hot path: no pagination params and no filters — serve the
		// lazily-encoded bare array (portal UI contract) in a single Write.
		if !paginated && isAllNamespaceSentinel(namespace) && owner == "" && oa == "" && filter == "" && search == "" {
			if b := snap.legacyAllJSON(); b != nil {
				_, _ = w.Write(b)
				return
			}
		}

		if !paginated {
			offsets := snap.matchOffsetsFiltered(namespace, owner, oa, filter, search)
			items := make([]workspaceItem, 0, len(offsets))
			for _, i := range offsets {
				items = append(items, snap.all[i])
			}
			_ = json.NewEncoder(w).Encode(items)
			return
		}

		items, total := snap.queryPage(namespace, owner, oa, filter, search, page, pageSize)
		_ = json.NewEncoder(w).Encode(workspaceListResponse{
			Items:      items,
			Total:      total,
			Page:       page,
			PageSize:   pageSize,
			TotalPages: (total + pageSize - 1) / pageSize,
		})
	}
}

// workspaceStatsHandler handles GET /api/workspaces/stats?namespace=... in O(1).
func workspaceStatsHandler(wc *workspaceCache) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", "GET")
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		namespace := r.URL.Query().Get("namespace")
		stats := wc.snapshot().statsFor(namespace)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(stats)
	}
}

func csvEscapeField(v string) string {
	if strings.ContainsAny(v, "\",\r\n") {
		return `"` + strings.ReplaceAll(v, `"`, `""`) + `"`
	}
	return v
}

// exportOAHandler handles GET /api/workspaces/export-oa — streams CSV of all
// matching workspaces that have a non-empty OA binding.
func exportOAHandler(wc *workspaceCache) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", "GET")
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		q := r.URL.Query()
		namespace := q.Get("namespace")
		filter := q.Get("filter")
		if filter == "" {
			filter = q.Get("phase")
		}
		filter = normalizePhaseFilter(filter)
		search := strings.TrimSpace(q.Get("search"))

		snap := wc.snapshot()
		offsets := snap.matchOffsetsFiltered(namespace, "", "", filter, search)

		var buf bytes.Buffer
		count := 0
		for _, idx := range offsets {
			it := &snap.all[idx]
			oa := strings.TrimSpace(it.OA)
			if oa == "" {
				continue
			}
			if count == 0 {
				// UTF-8 BOM + header matching Portal's existing CSV format.
				buf.WriteString("\ufeff用户ID,OA\r\n")
			}
			buf.WriteString(csvEscapeField(it.UserID))
			buf.WriteByte(',')
			buf.WriteString(csvEscapeField(oa))
			buf.WriteString("\r\n")
			count++
		}

		w.Header().Set("X-Export-Count", strconv.Itoa(count))
		if count == 0 {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="workspace-oa.csv"`)
		_, _ = w.Write(buf.Bytes())
	}
}

func writeWorkspaceSummaryFromItem(w http.ResponseWriter, item workspaceItem) {
	resp := map[string]any{
		"exists": true,
		"phase":  item.Phase,
		"url":    item.URL,
		"oa":     item.OA,
	}
	if item.StartedAt != nil {
		resp["startedAt"] = item.StartedAt
	}
	_ = json.NewEncoder(w).Encode(resp)
}

// getWorkspaceHandler handles GET /api/workspaces?userId=xxx — queries a single workspace's status.
func getWorkspaceHandler(c client.Client) http.HandlerFunc {
	return getWorkspaceHandlerWithCache(c, nil)
}

// getWorkspaceHandlerWithCache serves summary-only queries directly from
// workspaceCache when synced, and falls back to K8s Get when full spec is needed.
func getWorkspaceHandlerWithCache(c client.Client, wc *workspaceCache) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		userID := q.Get("userId")
		ctx := r.Context()
		wsName := sanitizeK8sName(fmt.Sprintf("ws-%s", userID))
		namespace := q.Get("namespace")
		if namespace == "" {
			namespace = "default"
		}

		summaryOnly := q.Get("summary") == "true" || q.Get("includeSpec") == "false" || q.Get("fields") == "summary"
		if summaryOnly && wc != nil && wc.isReady() {
			w.Header().Set("Content-Type", "application/json")
			item, ok := wc.get(namespace, wsName)
			if !ok {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"exists": false,
					"phase":  "",
					"url":    "",
				})
				return
			}
			writeWorkspaceSummaryFromItem(w, item)
			return
		}

		ws := &aiv1alpha1.Workspace{}
		err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: wsName}, ws)
		w.Header().Set("Content-Type", "application/json")
		if err != nil {
			if apierrors.IsNotFound(err) {
				json.NewEncoder(w).Encode(map[string]any{
					"exists": false,
					"phase":  "",
					"url":    "",
				})
				return
			}
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		url := getWorkspaceURL(userID, wsName, ws.Status.Endpoint)
		oa := getOAFromWorkspace(ws)
		resp := map[string]any{
			"exists": true,
			"phase":  ws.Status.Phase,
			"url":    url,
			"oa":     oa,
			"spec":   ws.Spec,
		}
		if ws.Status.StartedAt != nil {
			resp["startedAt"] = ws.Status.StartedAt
		}
		json.NewEncoder(w).Encode(resp)
	}
}

// workspaceStatusHandler handles GET /api/workspaces/status?userId=...&namespace=...
// directly from the local informer cache with zero APIServer overhead when synced.
func workspaceStatusHandler(c client.Client, wc *workspaceCache) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", "GET")
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		q := r.URL.Query()
		userID := strings.TrimSpace(q.Get("userId"))
		if userID == "" {
			http.Error(w, "Missing required parameter: userId", http.StatusBadRequest)
			return
		}
		namespace := q.Get("namespace")
		if namespace == "" {
			namespace = "default"
		}
		wsName := sanitizeK8sName(fmt.Sprintf("ws-%s", userID))

		w.Header().Set("Content-Type", "application/json")
		if wc != nil && wc.isReady() {
			item, ok := wc.get(namespace, wsName)
			if !ok {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"exists": false,
					"phase":  "",
					"url":    "",
				})
				return
			}
			writeWorkspaceSummaryFromItem(w, item)
			return
		}

		ws := &aiv1alpha1.Workspace{}
		if err := c.Get(r.Context(), types.NamespacedName{Namespace: namespace, Name: wsName}, ws); err != nil {
			if apierrors.IsNotFound(err) {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"exists": false,
					"phase":  "",
					"url":    "",
				})
				return
			}
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		resp := map[string]any{
			"exists": true,
			"phase":  ws.Status.Phase,
			"url":    getWorkspaceURL(userID, wsName, ws.Status.Endpoint),
			"oa":     getOAFromWorkspace(ws),
		}
		if ws.Status.StartedAt != nil {
			resp["startedAt"] = ws.Status.StartedAt
		}
		_ = json.NewEncoder(w).Encode(resp)
	}
}

// workspaceEventsHandler streams single-workspace status changes over SSE from
// workspaceCache with zero K8s APIServer polling.
func workspaceEventsHandler(wc *workspaceCache) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", "GET")
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		q := r.URL.Query()
		userID := strings.TrimSpace(q.Get("userId"))
		if userID == "" {
			http.Error(w, "Missing required parameter: userId", http.StatusBadRequest)
			return
		}
		namespace := q.Get("namespace")
		if namespace == "" {
			namespace = "default"
		}
		wsName := sanitizeK8sName(fmt.Sprintf("ws-%s", userID))
		closeOnTerminal := q.Get("closeOnTerminal") == "true" || q.Get("closeOnTerminal") == "1"

		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "Streaming unsupported", http.StatusInternalServerError)
			return
		}

		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.Header().Set("X-Accel-Buffering", "no")

		ch, unsub := wc.subscribe(namespace, wsName)
		defer unsub()

		emit := func(item workspaceItem, exists bool) {
			payload := map[string]any{
				"exists":    exists,
				"name":      wsName,
				"namespace": namespace,
				"phase":     "",
				"url":       "",
			}
			if exists {
				payload["phase"] = item.Phase
				payload["url"] = item.URL
				if item.StartedAt != nil {
					payload["startedAt"] = item.StartedAt
				}
			}
			b, _ := json.Marshal(payload)
			_, _ = fmt.Fprintf(w, "event: status\ndata: %s\n\n", b)
			flusher.Flush()
		}

		initial, exists := wc.get(namespace, wsName)
		emit(initial, exists)
		if closeOnTerminal && exists && (initial.Phase == string(aiv1alpha1.WorkspaceRunning) || initial.Phase == string(aiv1alpha1.WorkspaceFailed)) {
			return
		}

		keepalive := time.NewTicker(15 * time.Second)
		defer keepalive.Stop()

		for {
			select {
			case <-r.Context().Done():
				return
			case ev := <-ch:
				emit(ev.Item, !ev.Deleted)
				if closeOnTerminal && !ev.Deleted && (ev.Item.Phase == string(aiv1alpha1.WorkspaceRunning) || ev.Item.Phase == string(aiv1alpha1.WorkspaceFailed)) {
					return
				}
			case <-keepalive.C:
				_, _ = io.WriteString(w, ": keepalive\n\n")
				flusher.Flush()
			}
		}
	}
}

func isAsyncRequest(r *http.Request, bodyAsync bool) bool {
	if bodyAsync {
		return true
	}
	v := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("async")))
	return v == "true" || v == "1"
}

func writeAsyncAccepted(w http.ResponseWriter, userID, wsName, namespace, phase, endpoint string) {
	if phase == "" {
		phase = string(aiv1alpha1.WorkspacePending)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"name":      wsName,
		"namespace": namespace,
		"phase":     phase,
		"url":       getWorkspaceURL(userID, wsName, endpoint),
		"async":     true,
	})
}

// createOrUpdateWorkspaceHandler handles POST /api/workspaces — creates a new workspace or updates an existing one.
func createOrUpdateWorkspaceHandler(c client.Client, wc *workspaceCache) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req workspaceRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.UserID == "" {
			http.Error(w, "Invalid request body", http.StatusBadRequest)
			return
		}
		if req.Image == "" {
			http.Error(w, "Missing required parameter: image", http.StatusBadRequest)
			return
		}

		ctx := r.Context()
		namespace := req.Namespace
		if namespace == "" {
			namespace = "default"
		}
		wsName := sanitizeK8sName(fmt.Sprintf("ws-%s", req.UserID))

		ws := &aiv1alpha1.Workspace{}
		err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: wsName}, ws)
		created := false
		if err != nil {
			if apierrors.IsNotFound(err) {
				if err := createNewWorkspace(ctx, c, &req, wsName, namespace, req.UserID); err != nil {
					log.Printf("Failed to create Workspace: %v", err)
					http.Error(w, err.Error(), http.StatusInternalServerError)
					return
				}
				created = true
				log.Printf("Successfully created Workspace resource: %s", wsName)
			} else {
				log.Printf("Failed to fetch Workspace: %v", err)
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
		} else {
			if err := updateExistingWorkspace(ctx, c, ws, &req, wsName, namespace); err != nil {
				log.Printf("Failed to update Workspace: %v", err)
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
		}

		if isAsyncRequest(r, req.Async) {
			phase := string(ws.Status.Phase)
			endpoint := ws.Status.Endpoint
			if created {
				phase = string(aiv1alpha1.WorkspacePending)
				endpoint = ""
			}
			writeAsyncAccepted(w, req.UserID, wsName, namespace, phase, endpoint)
			return
		}

		// Poll until Workspace status.phase is Running or Failed
		pollWorkspaceRunning(ctx, c, wc, w, req.UserID, wsName, namespace, "Workspace creation timed out")
	}
}

// createNewWorkspace creates a brand new Workspace CR with default values applied.
func createNewWorkspace(ctx context.Context, c client.Client, req *workspaceRequest, wsName, namespace, ownerID string) error {
	port := req.Port
	if port == 0 {
		port = 4096
	}
	storageSize := req.StorageSize
	if storageSize == "" {
		storageSize = "1Gi"
	}
	idleTimeout := req.IdleTimeout
	if idleTimeout == "" {
		idleTimeout = "5m"
	}

	cmdList := req.Command
	if len(cmdList) == 0 && len(req.Cmd) > 0 {
		cmdList = req.Cmd
	}

	labels := make(map[string]string)
	if namespace == "bocomwork" {
		if oa := getOAValue(req.Env); oa != "" {
			labels["oa"] = oa
		}
	}

	ws := &aiv1alpha1.Workspace{
		ObjectMeta: metav1.ObjectMeta{
			Name:      wsName,
			Namespace: namespace,
			Labels:    labels,
		},
		Spec: aiv1alpha1.WorkspaceSpec{
			Owner:       ownerID,
			IdleTimeout: idleTimeout,
			Runtime: aiv1alpha1.RuntimeSpec{
				Image:            req.Image,
				Port:             port,
				CPU:              req.CPU,
				Memory:           req.Memory,
				Env:              req.Env,
				Command:          cmdList,
				Args:             req.Args,
				VolumeMounts:     req.VolumeMounts,
				PostStartScript:  req.PostStartScript,
				HealthPath:       req.HealthPath,
				RuntimeClassName: req.RuntimeClassName,
				InitContainers:   req.InitContainers,
			},
			Storage: aiv1alpha1.StorageSpec{
				Size:         storageSize,
				StorageClass: req.StorageClass,
			},
			SharedVolumeMounts:    req.SharedVolumeMounts,
			ConfigMapVolumeMounts: req.ConfigMapVolumeMounts,
			NetworkPolicy:         req.NetworkPolicy,
		},
	}
	return c.Create(ctx, ws)
}

// isSliceDifferent returns true if two slices are different, treating both empty and nil slices as equal length 0.
func isSliceDifferent[T any](current []T, req []T) bool {
	if len(current) == 0 && len(req) == 0 {
		return false
	}
	return !reflect.DeepEqual(current, req)
}

// updateExistingWorkspace applies spec changes and resets LastActiveTime to resume a workspace.
func updateExistingWorkspace(ctx context.Context, c client.Client, ws *aiv1alpha1.Workspace, req *workspaceRequest, wsName, namespace string) error {
	attempt := 0
	var latestWs *aiv1alpha1.Workspace

	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var currentWs *aiv1alpha1.Workspace
		if attempt == 0 && ws != nil && ws.ResourceVersion != "" {
			currentWs = ws.DeepCopy()
		} else {
			currentWs = &aiv1alpha1.Workspace{}
			if err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: wsName}, currentWs); err != nil {
				return err
			}
		}
		attempt++

		needsUpdate := false
		if currentWs.Spec.Stopped {
			currentWs.Spec.Stopped = false
			needsUpdate = true
		}

		// Update specifications if explicitly passed in the request payload
		if req.Image != "" && currentWs.Spec.Runtime.Image != req.Image {
			currentWs.Spec.Runtime.Image = req.Image
			needsUpdate = true
		}
		if req.Port != 0 && currentWs.Spec.Runtime.Port != req.Port {
			currentWs.Spec.Runtime.Port = req.Port
			needsUpdate = true
		}
		if req.CPU != "" && currentWs.Spec.Runtime.CPU != req.CPU {
			currentWs.Spec.Runtime.CPU = req.CPU
			needsUpdate = true
		}
		if req.Memory != "" && currentWs.Spec.Runtime.Memory != req.Memory {
			currentWs.Spec.Runtime.Memory = req.Memory
			needsUpdate = true
		}
		if req.Env != nil && isSliceDifferent(currentWs.Spec.Runtime.Env, req.Env) {
			currentWs.Spec.Runtime.Env = req.Env
			needsUpdate = true
		}
		cmdList := req.Command
		if len(cmdList) == 0 && len(req.Cmd) > 0 {
			cmdList = req.Cmd
		}
		if cmdList != nil && isSliceDifferent(currentWs.Spec.Runtime.Command, cmdList) {
			currentWs.Spec.Runtime.Command = cmdList
			needsUpdate = true
		}
		if req.Args != nil && isSliceDifferent(currentWs.Spec.Runtime.Args, req.Args) {
			currentWs.Spec.Runtime.Args = req.Args
			needsUpdate = true
		}
		if req.VolumeMounts != nil && isSliceDifferent(currentWs.Spec.Runtime.VolumeMounts, req.VolumeMounts) {
			currentWs.Spec.Runtime.VolumeMounts = req.VolumeMounts
			needsUpdate = true
		}
		if req.PostStartScript != "" && currentWs.Spec.Runtime.PostStartScript != req.PostStartScript {
			currentWs.Spec.Runtime.PostStartScript = req.PostStartScript
			needsUpdate = true
		}
		if req.HealthPath != "" && currentWs.Spec.Runtime.HealthPath != req.HealthPath {
			currentWs.Spec.Runtime.HealthPath = req.HealthPath
			needsUpdate = true
		}
		if req.StorageSize != "" && currentWs.Spec.Storage.Size != req.StorageSize {
			currentWs.Spec.Storage.Size = req.StorageSize
			needsUpdate = true
		}
		if req.StorageClass != "" && currentWs.Spec.Storage.StorageClass != req.StorageClass {
			currentWs.Spec.Storage.StorageClass = req.StorageClass
			needsUpdate = true
		}
		if req.IdleTimeout != "" && currentWs.Spec.IdleTimeout != req.IdleTimeout {
			currentWs.Spec.IdleTimeout = req.IdleTimeout
			needsUpdate = true
		}
		if req.SharedVolumeMounts != nil && isSliceDifferent(currentWs.Spec.SharedVolumeMounts, req.SharedVolumeMounts) {
			currentWs.Spec.SharedVolumeMounts = req.SharedVolumeMounts
			needsUpdate = true
		}
		if req.ConfigMapVolumeMounts != nil && isSliceDifferent(currentWs.Spec.ConfigMapVolumeMounts, req.ConfigMapVolumeMounts) {
			currentWs.Spec.ConfigMapVolumeMounts = req.ConfigMapVolumeMounts
			needsUpdate = true
		}
		if req.InitContainers != nil && isSliceDifferent(currentWs.Spec.Runtime.InitContainers, req.InitContainers) {
			currentWs.Spec.Runtime.InitContainers = req.InitContainers
			needsUpdate = true
		}
		if req.RuntimeClassName != nil && (currentWs.Spec.Runtime.RuntimeClassName == nil || *currentWs.Spec.Runtime.RuntimeClassName != *req.RuntimeClassName) {
			currentWs.Spec.Runtime.RuntimeClassName = req.RuntimeClassName
			needsUpdate = true
		}
		if req.NetworkPolicy != nil && !reflect.DeepEqual(currentWs.Spec.NetworkPolicy, req.NetworkPolicy) {
			currentWs.Spec.NetworkPolicy = req.NetworkPolicy
			needsUpdate = true
		}
		if namespace == "bocomwork" {
			if oa := getOAValue(req.Env); oa != "" {
				if currentWs.Labels == nil {
					currentWs.Labels = make(map[string]string)
				}
				if currentWs.Labels["oa"] != oa {
					currentWs.Labels["oa"] = oa
					needsUpdate = true
				}
			}
		}

		if needsUpdate {
			if err := c.Update(ctx, currentWs); err != nil {
				return err
			}
			log.Printf("Updated existing Workspace spec: %s", wsName)
		}
		latestWs = currentWs
		return nil
	})
	if err != nil {
		return fmt.Errorf("failed to update Workspace spec: %w", err)
	}

	// Always update LastActiveTime to now when the user starts/resumes the workspace,
	// which wakes it up from Sleeping state.
	statusAttempt := 0
	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var currentWs *aiv1alpha1.Workspace
		if statusAttempt == 0 && latestWs != nil {
			currentWs = latestWs
		} else {
			currentWs = &aiv1alpha1.Workspace{}
			if err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: wsName}, currentWs); err != nil {
				return err
			}
		}
		statusAttempt++
		currentWs.Status.LastActiveTime = &metav1.Time{Time: time.Now()}
		if err := c.Status().Update(ctx, currentWs); err != nil {
			return err
		}
		latestWs = currentWs
		return nil
	})
	if err != nil {
		return fmt.Errorf("failed to update Workspace lastActiveTime: %w", err)
	}
	if ws != nil && latestWs != nil {
		*ws = *latestWs
	}
	log.Printf("Updated Workspace lastActiveTime: %s", wsName)
	return nil
}

// getCanaryHeader checks if a canary header is configured in environment / config (e.g. CANARY="new").
func getCanaryHeader() string {
	if val := os.Getenv("CANARY"); val != "" {
		return val
	}
	if val := os.Getenv("X_CANARY"); val != "" {
		return val
	}
	if val := os.Getenv("CANARY_HEADER"); val != "" {
		return val
	}
	if val := os.Getenv("WORKSPACE_CANARY_HEADER"); val != "" {
		return val
	}
	return ""
}

// pollWorkspaceRunning polls the workspace status until it reaches Running or Failed state,
// and verifies that the Ingress route is healthy and serving before writing the JSON result.
//
// Status is read from the local informer view (workspaceCache) instead of issuing a direct
// GET on every tick: the informer carries exactly the status the API server holds, so the
// poll no longer spends API-server quota (2 GETs/s per pending request). The observable
// contract is unchanged — same 500ms cadence, same 30s deadline, same status codes and JSON
// bodies. A cache miss (CR created moments ago and the ADD event has not landed yet, or it
// was just deleted) falls back to a direct read, preserving the original error semantics.
const defaultWorkspacePollTimeout = 30 * time.Second

func pollWorkspaceRunning(ctx context.Context, c client.Client, wc *workspaceCache, w http.ResponseWriter, userID, wsName, namespace, timeoutMsg string) {
	timeoutDuration := defaultWorkspacePollTimeout
	if envTimeout := os.Getenv("WORKSPACE_POLL_TIMEOUT"); envTimeout != "" {
		if d, err := time.ParseDuration(envTimeout); err == nil {
			timeoutDuration = d
		}
	}
	timeout := time.After(timeoutDuration)
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-timeout:
			// The informer view can lag behind the API server (watch reconnect, slow
			// event delivery). Confirm with a direct read (wc = nil) before reporting
			// a timeout so a stale cache never turns a healthy workspace into a 504.
			if currentWs, err := loadWorkspaceForPoll(ctx, c, nil, namespace, wsName); err == nil {
				if writeRunningResult(ctx, w, currentWs, userID, wsName) {
					return
				}
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusGatewayTimeout)
			json.NewEncoder(w).Encode(map[string]string{
				"error": timeoutMsg,
				"phase": "Timeout",
			})
			return
		case <-ctx.Done():
			return
		case <-ticker.C:
			currentWs, err := loadWorkspaceForPoll(ctx, c, wc, namespace, wsName)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}

			if currentWs.Status.Phase == aiv1alpha1.WorkspaceFailed {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusServiceUnavailable)
				json.NewEncoder(w).Encode(map[string]string{
					"error": "Workspace failed to start",
					"phase": string(currentWs.Status.Phase),
				})
				return
			}

			// Running only means the Deployment reported ready replicas; the Ingress
			// route is verified end-to-end before the URL is handed out. While the
			// route is still warming up, keep polling.
			if writeRunningResult(ctx, w, currentWs, userID, wsName) {
				return
			}
		}
	}
}

// loadWorkspaceForPoll resolves the Workspace state the poll loop acts on. The informer
// view is the primary source; a direct read covers the window right after creation, before
// the informer has delivered the object, and keeps the original 500-on-error behaviour.
func loadWorkspaceForPoll(ctx context.Context, c client.Client, wc *workspaceCache, namespace, name string) (*aiv1alpha1.Workspace, error) {
	if wc != nil {
		if item, ok := wc.get(namespace, name); ok {
			return workspaceFromItem(item), nil
		}
	}
	currentWs := &aiv1alpha1.Workspace{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, currentWs); err != nil {
		return nil, err
	}
	return currentWs, nil
}

// workspaceFromItem rebuilds the part of the Workspace the readiness path reads:
// namespace, phase, endpoint and health path. The informer DTO keeps only these fields, so
// full CR objects are never retained in the API server's heap.
func workspaceFromItem(item workspaceItem) *aiv1alpha1.Workspace {
	ws := &aiv1alpha1.Workspace{}
	ws.Namespace = item.Namespace
	ws.Status.Phase = aiv1alpha1.WorkspacePhase(item.Phase)
	ws.Status.Endpoint = item.Endpoint
	ws.Spec.Runtime.HealthPath = item.HealthPath
	return ws
}

// writeRunningResult verifies the workspace is Running and actually served through the
// Ingress, then writes the success payload. It reports whether a response was written, so
// the caller keeps polling while the Ingress route warms up.
func writeRunningResult(ctx context.Context, w http.ResponseWriter, ws *aiv1alpha1.Workspace, userID, wsName string) bool {
	if ws.Status.Phase != aiv1alpha1.WorkspaceRunning {
		return false
	}
	if !probeWorkspaceViaIngress(ctx, userID, wsName, ws) {
		return false
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{
		"url":   getWorkspaceURL(userID, wsName, ws.Status.Endpoint),
		"phase": string(ws.Status.Phase),
	})
	return true
}

// probeWorkspaceViaIngress sends an HTTP GET probe through Ingress to verify route readiness.
// When namespace is "bocomwork", it sets Cookie: oa=<effectiveOA> and probes the bocomwork Ingress endpoint.
func probeWorkspaceViaIngress(ctx context.Context, userID, wsName string, ws *aiv1alpha1.Workspace) bool {
	healthPath := ws.Spec.Runtime.HealthPath
	if healthPath == "" {
		healthPath = "/health"
	}
	if !strings.HasPrefix(healthPath, "/") {
		healthPath = "/" + healthPath
	}

	cookieHeader := fmt.Sprintf("oa=%s; WorkspaceUser=%s", userID, userID)
	if canary := getCanaryHeader(); canary != "" {
		cookieHeader = fmt.Sprintf("%s; X-Canary=%s", cookieHeader, canary)
	}

	var probeURL string

	if ws.Namespace == "bocomwork" {
		var probeBaseURL string
		if envProbe := os.Getenv("WORKSPACE_INGRESS_PROBE_URL"); envProbe != "" {
			probeBaseURL = envProbe
		} else if envBase := os.Getenv("WORKSPACE_BASE_URL"); envBase != "" {
			probeBaseURL = envBase
		}

		if probeBaseURL != "" {
			probeBaseURL = strings.TrimSuffix(probeBaseURL, "/")
			probeBaseURL = strings.TrimSuffix(probeBaseURL, "/ws")
			probeBaseURL = strings.TrimSuffix(probeBaseURL, "/")
			probeURL = fmt.Sprintf("%s%s", probeBaseURL, healthPath)
		} else {
			endpoint := ws.Status.Endpoint
			if endpoint == "" {
				domain := os.Getenv("WORKSPACE_DOMAIN")
				if domain == "" {
					domain = "localhost"
				}
				endpoint = fmt.Sprintf("%s.%s", wsName, domain)
			}
			probeURL = fmt.Sprintf("http://%s%s", endpoint, healthPath)
		}
	} else {
		endpoint := ws.Status.Endpoint
		if endpoint == "" {
			baseURL := os.Getenv("WORKSPACE_BASE_URL")
			if baseURL != "" {
				probeURL = fmt.Sprintf("%s%s", strings.TrimSuffix(baseURL, "/"), healthPath)
			} else {
				domain := os.Getenv("WORKSPACE_DOMAIN")
				if domain == "" {
					domain = "localhost"
				}
				endpoint = fmt.Sprintf("%s.%s", wsName, domain)
				probeURL = fmt.Sprintf("http://%s%s", endpoint, healthPath)
			}
		} else {
			probeURL = fmt.Sprintf("http://%s%s", endpoint, healthPath)
		}
	}

	return doSingleProbe(ctx, probeURL, cookieHeader, userID)
}

func newProbeTransport() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.MaxIdleConns = 500
	t.MaxIdleConnsPerHost = 200
	t.IdleConnTimeout = 90 * time.Second
	return t
}

var probeHTTPClient = &http.Client{
	Timeout:   2 * time.Second,
	Transport: newProbeTransport(),
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

// doSingleProbe sends a single probe request with Cookie header and checks whether Ingress successfully forwarded to the Pod.
func doSingleProbe(ctx context.Context, probeURL, cookieHeader, userID string) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, probeURL, nil)
	if err != nil {
		log.Printf("Workspace: ws-%s Failed to create Ingress probe request for %s: %v", userID, probeURL, err)
		return false
	}

	if cookieHeader != "" {
		req.Header.Set("Cookie", cookieHeader)
	}

	req.Header.Set("User-Agent", "Workspace-Ingress-Probe/1.0")

	resp, err := probeHTTPClient.Do(req)
	if err != nil {
		log.Printf("Workspace: ws-%s Ingress probe to %s failed (network/connect): %v", userID, probeURL, err)
		return false
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		_ = resp.Body.Close()
	}()

	if resp.StatusCode >= 200 && resp.StatusCode < 400 {
		log.Printf("Workspace: ws-%s Ingress probe to %s succeeded (status: %d)", userID, probeURL, resp.StatusCode)
		return true
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		log.Printf("Workspace: ws-%s Ingress probe to %s reached target application (status: %d)", userID, probeURL, resp.StatusCode)
		return true
	}

	log.Printf("Workspace: ws-%s Ingress probe to %s waiting for route sync (status: %d)", userID, probeURL, resp.StatusCode)
	return false
}

func stopWorkspaceHandler(c client.Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		var req struct {
			UserID    string `json:"userId"`
			Namespace string `json:"namespace,omitempty"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.UserID == "" {
			http.Error(w, "Invalid request body", http.StatusBadRequest)
			return
		}

		ctx := r.Context()
		namespace := req.Namespace
		if namespace == "" {
			namespace = "default"
		}
		wsName := sanitizeK8sName(fmt.Sprintf("ws-%s", req.UserID))

		err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
			ws := &aiv1alpha1.Workspace{}
			if err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: wsName}, ws); err != nil {
				return err
			}
			ws.Spec.Stopped = true
			return c.Update(ctx, ws)
		})
		if err != nil {
			log.Printf("Failed to stop Workspace %s: %v", wsName, err)
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		log.Printf("Successfully stopped Workspace %s (replicas set to 0)", wsName)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{
			"status": "stopped",
		})
	}
}

func wakeupWorkspaceHandler(c client.Client, wc *workspaceCache) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		var req struct {
			UserID    string `json:"userId"`
			Namespace string `json:"namespace,omitempty"`
			Async     bool   `json:"async,omitempty"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.UserID == "" {
			http.Error(w, "Invalid request body", http.StatusBadRequest)
			return
		}

		ctx := r.Context()
		namespace := req.Namespace
		if namespace == "" {
			namespace = "default"
		}
		wsName := sanitizeK8sName(fmt.Sprintf("ws-%s", req.UserID))

		var latestWs *aiv1alpha1.Workspace
		// Update stopped to false if it was manually stopped, reusing the fetched object for status update.
		err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
			ws := &aiv1alpha1.Workspace{}
			if err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: wsName}, ws); err != nil {
				return err
			}
			if ws.Spec.Stopped {
				ws.Spec.Stopped = false
				if err := c.Update(ctx, ws); err != nil {
					return err
				}
			}
			latestWs = ws
			return nil
		})
		if err != nil {
			if apierrors.IsNotFound(err) {
				http.Error(w, "Workspace not found", http.StatusNotFound)
				return
			}
			log.Printf("Failed to resume Workspace spec: %v", err)
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		// Always update LastActiveTime to now when waking it up from Sleeping state
		statusAttempt := 0
		err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
			var ws *aiv1alpha1.Workspace
			if statusAttempt == 0 && latestWs != nil {
				ws = latestWs
			} else {
				ws = &aiv1alpha1.Workspace{}
				if err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: wsName}, ws); err != nil {
					return err
				}
			}
			statusAttempt++
			ws.Status.LastActiveTime = &metav1.Time{Time: time.Now()}
			if err := c.Status().Update(ctx, ws); err != nil {
				return err
			}
			latestWs = ws
			return nil
		})
		if err != nil {
			log.Printf("Failed to update Workspace lastActiveTime in wakeup: %v", err)
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		log.Printf("Successfully woke up Workspace lastActiveTime: %s", wsName)

		if isAsyncRequest(r, req.Async) {
			phase := ""
			endpoint := ""
			if latestWs != nil {
				phase = string(latestWs.Status.Phase)
				endpoint = latestWs.Status.Endpoint
			}
			writeAsyncAccepted(w, req.UserID, wsName, namespace, phase, endpoint)
			return
		}

		// Poll until Workspace status.phase is Running or Failed
		pollWorkspaceRunning(ctx, c, wc, w, req.UserID, wsName, namespace, "Workspace wakeup timed out")
	}
}

func getWorkspaceURL(userID string, wsName string, endpoint string) string {
	baseURL := os.Getenv("WORKSPACE_BASE_URL")
	if baseURL != "" {
		baseURL = strings.TrimSuffix(baseURL, "/")
		return fmt.Sprintf("%s/%s/", baseURL, userID)
	}

	if endpoint == "" {
		domain := os.Getenv("WORKSPACE_DOMAIN")
		if domain == "" {
			domain = "localhost"
		}
		endpoint = fmt.Sprintf("%s.%s", wsName, domain)
	}
	endpoint = strings.TrimPrefix(endpoint, "http://")
	endpoint = strings.TrimPrefix(endpoint, "https://")
	endpoint = strings.TrimSuffix(endpoint, "/")
	return fmt.Sprintf("http://%s/", endpoint)
}

// sanitizeK8sName converts a raw string into a valid Kubernetes resource name (RFC 1123).
// Rules: lowercase, only [a-z0-9-], no leading/trailing hyphens, max 63 chars.
var invalidK8sChars = regexp.MustCompile(`[^a-z0-9-]+`)

func sanitizeK8sName(name string) string {
	name = strings.ToLower(name)
	name = strings.ReplaceAll(name, "_", "-")
	name = invalidK8sChars.ReplaceAllString(name, "-")
	name = strings.Trim(name, "-")
	if len(name) > 63 {
		name = strings.TrimRight(name[:63], "-")
	}
	return name
}

var (
	portalUsername = os.Getenv("USERNAME")
	portalPassword = os.Getenv("PASSWORD")
	expectedToken  string
	authEnabled    bool
)

func init() {
	if portalUsername != "" {
		authEnabled = true
		hasher := sha256.New()
		hasher.Write([]byte(portalUsername + ":" + portalPassword))
		expectedToken = fmt.Sprintf("%x", hasher.Sum(nil))
		log.Printf("Portal authentication enabled. Username: %s", portalUsername)
	} else {
		log.Println("Portal authentication disabled (USERNAME not set).")
	}
}

func isAuthorized(r *http.Request) bool {
	if !authEnabled {
		return true
	}
	cookie, err := r.Cookie("session_token")
	if err != nil {
		return false
	}
	return cookie.Value == expectedToken
}

func requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !isAuthorized(r) {
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	}
}

func loginHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	usernameOK := subtle.ConstantTimeCompare([]byte(req.Username), []byte(portalUsername)) == 1
	passwordOK := subtle.ConstantTimeCompare([]byte(req.Password), []byte(portalPassword)) == 1
	if usernameOK && passwordOK {
		secure := r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
		http.SetCookie(w, &http.Cookie{
			Name:     "session_token",
			Value:    expectedToken,
			Path:     "/",
			HttpOnly: true,
			Secure:   secure,
			MaxAge:   86400 * 7, // 7 days
			SameSite: http.SameSiteLaxMode,
		})
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"success": true})
		return
	}

	http.Error(w, "用户名或密码错误", http.StatusUnauthorized)
}

func logoutHandler(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     "session_token",
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		MaxAge:   -1,
	})
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"success": true})
}

func authCheckHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"authenticated": isAuthorized(r),
		"authEnabled":   authEnabled,
	})
}

//go:embed portal.html
var portalHTML string

// portalETag lets browsers revalidate the single-file bundle cheaply after a
// deployment instead of re-downloading it on every visit.
var portalETag = fmt.Sprintf(`"%x"`, sha256.Sum256([]byte(portalHTML)))

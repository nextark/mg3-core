// sw_gpu_shim.c — DRM master + connector/mode discovery, GBM surface,
// EGL/GLES2 context and vsync-paced KMS page flips. See gpu_shim.h; it follows
// the route the M1 render spike proved, verbatim.
#include "gpu_shim.h"

#include <errno.h>
#include <fcntl.h>
#include <poll.h>
#include <stdarg.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>

#include <gbm.h>
#include <EGL/egl.h>
#include <EGL/eglext.h>
#include <GLES2/gl2.h>
#include <drm_fourcc.h>
#include <xf86drm.h>
#include <xf86drmMode.h>

#ifndef EGL_PLATFORM_GBM_MESA
#define EGL_PLATFORM_GBM_MESA 0x31D7
#endif

#define SW_ERRLEN_MAX 512

struct sw_gpu {
	int fd;
	struct gbm_device* gdev;
	struct gbm_surface* gsurf;
	EGLDisplay dpy;
	EGLConfig egl_cfg;
	EGLContext ctx;
	EGLSurface esurf;
	uint32_t fourcc; // scanout format = the EGL config's native visual
	uint32_t crtc_id;
	uint32_t conn_id;
	drmModeModeInfo mode;
	drmModeCrtc* saved;
	int w, h;
	int first_frame;
	int flip_pending;
	struct gbm_bo* prev_bo;
	uint32_t prev_fb;
};

static void seterr(char* err, int errlen, const char* fmt, ...) {
	if (!err || errlen <= 0) return;
	va_list ap;
	va_start(ap, fmt);
	vsnprintf(err, (size_t)errlen, fmt, ap);
	va_end(ap);
	err[errlen - 1] = 0;
}

static void page_flip_handler(int fd, unsigned int seq, unsigned int tv_sec,
                              unsigned int tv_usec, void* user_data) {
	(void)fd; (void)seq; (void)tv_sec; (void)tv_usec;
	int* pending = (int*)user_data;
	if (pending) *pending = 0;
}

// drain_flip waits for the in-flight page flip event, distinguishing
// EINTR (retry) from timeout (error) — the spike's teardown nit.
static int drain_flip(sw_gpu* g, char* err, int errlen) {
	if (!g->flip_pending) return 0;
	for (;;) {
		struct pollfd pfd = { .fd = g->fd, .events = POLLIN };
		int r = poll(&pfd, 1, 1000);
		if (r < 0 && errno == EINTR) continue;
		if (r == 0) {
			seterr(err, errlen, "page flip event timed out");
			g->flip_pending = 0;
			return -1;
		}
		if (r < 0) {
			seterr(err, errlen, "poll: %s", strerror(errno));
			g->flip_pending = 0;
			return -1;
		}
		drmEventContext ev = { .version = 2, .page_flip_handler = page_flip_handler };
		if (drmHandleEvent(g->fd, &ev) != 0) {
			seterr(err, errlen, "drmHandleEvent: %s", strerror(errno));
			g->flip_pending = 0;
			return -1;
		}
		if (!g->flip_pending) return 0;
	}
}

// pick_config enumerates instead of filtering: NVIDIA's eglChooseConfig
// returns zero matches for EGL_NATIVE_VISUAL_ID constraints even though the
// configs exist (measured 2026-10-28). Prefer the spike's XRGB8888 visual.
static int pick_config(sw_gpu* g, char* err, int errlen) {
	EGLint base[] = {
		EGL_SURFACE_TYPE, EGL_WINDOW_BIT,
		EGL_RENDERABLE_TYPE, EGL_OPENGL_ES2_BIT,
		EGL_NONE
	};
	EGLConfig cfgs[64];
	EGLint n = 0;
	if (!eglChooseConfig(g->dpy, base, cfgs, 64, &n) || n < 1) {
		seterr(err, errlen, "eglChooseConfig: 0x%x", eglGetError());
		return -1;
	}
	int best = 0;
	for (int i = 0; i < n; i++) {
		EGLint vis = 0;
		eglGetConfigAttrib(g->dpy, cfgs[i], EGL_NATIVE_VISUAL_ID, &vis);
		if ((uint32_t)vis == (uint32_t)GBM_FORMAT_XRGB8888) {
			best = i;
			break;
		}
	}
	g->egl_cfg = cfgs[best];
	return 0;
}

// pick_connector finds a connected DP/HDMI connector and a mode, preferring
// prefer_w x prefer_h at the highest refresh; falls back to the first mode.
static int pick_connector(sw_gpu* g, int prefer_w, int prefer_h,
                          drmModeRes* res, char* err, int errlen) {
	int best_is_preferred = 0;
	for (int i = 0; i < res->count_connectors; i++) {
		drmModeConnector* conn = drmModeGetConnector(g->fd, res->connectors[i]);
		if (!conn) continue;
		int usable = conn->connection == DRM_MODE_CONNECTED && conn->count_modes > 0;
		int io_ok = conn->connector_type == DRM_MODE_CONNECTOR_DisplayPort ||
		            conn->connector_type == DRM_MODE_CONNECTOR_HDMIA ||
		            conn->connector_type == DRM_MODE_CONNECTOR_HDMIB;
		if (!usable) { drmModeFreeConnector(conn); continue; }
		if (!io_ok && g->conn_id) { drmModeFreeConnector(conn); continue; }

		int best = 0, best_score = -1;
		for (int m = 0; m < conn->count_modes; m++) {
			drmModeModeInfo* md = &conn->modes[m];
			int score = 0;
			if (prefer_w > 0 && (int)md->hdisplay == prefer_w &&
			    (int)md->vdisplay == prefer_h) score += 1000;
			score += (int)(md->vrefresh % 1000);
			if (score > best_score) { best_score = score; best = m; }
		}
		uint32_t crtc_id = 0;
		if (conn->encoder_id) {
			drmModeEncoder* enc = drmModeGetEncoder(g->fd, conn->encoder_id);
			if (enc) { crtc_id = enc->crtc_id; drmModeFreeEncoder(enc); }
		}
		if (!crtc_id) {
			for (int e = 0; e < res->count_crtcs && !crtc_id; e++) crtc_id = res->crtcs[e];
		}
		if (!crtc_id) { drmModeFreeConnector(conn); continue; }

		g->conn_id = conn->connector_id;
		g->crtc_id = crtc_id;
		g->mode = conn->modes[best];
		g->w = (int)g->mode.hdisplay;
		g->h = (int)g->mode.vdisplay;
		best_is_preferred = best_score >= 1000;
		drmModeFreeConnector(conn);
		if (best_is_preferred) return 0;
	}
	if (!g->conn_id) {
		seterr(err, errlen, "no connected DP/HDMI connector with modes");
		return -1;
	}
	return 0;
}

sw_gpu* sw_gpu_init(const char* card_path, int prefer_w, int prefer_h,
                    char* err, int errlen) {
	sw_gpu* g = (sw_gpu*)calloc(1, sizeof(sw_gpu));
	if (!g) { seterr(err, errlen, "oom"); return NULL; }
	g->fd = -1;
	g->dpy = EGL_NO_DISPLAY;
	g->ctx = EGL_NO_CONTEXT;
	g->esurf = EGL_NO_SURFACE;
	g->fd = open(card_path, O_RDWR | O_CLOEXEC);
	if (g->fd < 0) {
		seterr(err, errlen, "open %s: %s", card_path, strerror(errno));
		goto fail;
	}
	if (drmSetMaster(g->fd) != 0) {
		seterr(err, errlen, "drmSetMaster: %s (another DRM master active?)",
		       strerror(errno));
		goto fail;
	}
	drmModeRes* res = drmModeGetResources(g->fd);
	if (!res) {
		seterr(err, errlen, "drmModeGetResources: %s", strerror(errno));
		goto fail;
	}
	if (pick_connector(g, prefer_w, prefer_h, res, err, errlen) != 0) {
		drmModeFreeResources(res);
		goto fail;
	}
	drmModeFreeResources(res);

	g->saved = drmModeGetCrtc(g->fd, g->crtc_id);
	if (!g->saved) {
		seterr(err, errlen, "drmModeGetCrtc: %s", strerror(errno));
		goto fail;
	}

	g->gdev = gbm_create_device(g->fd);
	if (!g->gdev) { seterr(err, errlen, "gbm_create_device failed"); goto fail; }

	PFNEGLGETPLATFORMDISPLAYEXTPROC get_plat =
	    (PFNEGLGETPLATFORMDISPLAYEXTPROC)eglGetProcAddress("eglGetPlatformDisplayEXT");
	if (!get_plat) {
		seterr(err, errlen, "eglGetPlatformDisplayEXT unavailable");
		goto fail;
	}
	g->dpy = get_plat(EGL_PLATFORM_GBM_MESA, (void*)g->gdev, NULL);
	if (g->dpy == EGL_NO_DISPLAY) {
		seterr(err, errlen, "eglGetPlatformDisplayEXT(GBM) failed: 0x%x", eglGetError());
		goto fail;
	}
	EGLint major, minor;
	if (!eglInitialize(g->dpy, &major, &minor)) {
		seterr(err, errlen, "eglInitialize: 0x%x", eglGetError());
		goto fail;
	}
	if (!eglBindAPI(EGL_OPENGL_ES_API)) {
		seterr(err, errlen, "eglBindAPI(ES): 0x%x", eglGetError());
		goto fail;
	}
	if (pick_config(g, err, errlen) != 0) {
		goto fail;
	}
	EGLint ctx_attribs[] = { EGL_CONTEXT_CLIENT_VERSION, 2, EGL_NONE };
	g->ctx = eglCreateContext(g->dpy, g->egl_cfg, EGL_NO_CONTEXT, ctx_attribs);
	if (g->ctx == EGL_NO_CONTEXT) {
		seterr(err, errlen, "eglCreateContext: 0x%x", eglGetError());
		goto fail;
	}

	// The GBM surface format MUST be the chosen config's native visual;
	// mismatched surface/fb formats yield half-pitch BOs and EINVAL on
	// AddFB2 (RGB565 configs allocate 2 bytes/px).
	EGLint visual = 0;
	eglGetConfigAttrib(g->dpy, g->egl_cfg, EGL_NATIVE_VISUAL_ID, &visual);
	g->fourcc = visual != 0 ? (uint32_t)visual : (uint32_t)GBM_FORMAT_XRGB8888;
	g->gsurf = gbm_surface_create(g->gdev, (uint32_t)g->w, (uint32_t)g->h,
	                              g->fourcc,
	                              GBM_BO_USE_SCANOUT | GBM_BO_USE_RENDERING);
	if (!g->gsurf) {
		seterr(err, errlen, "gbm_surface_create(format=0x%x) failed", g->fourcc);
		goto fail;
	}
	g->esurf = eglCreateWindowSurface(g->dpy, g->egl_cfg,
	                                  (EGLNativeWindowType)g->gsurf, NULL);
	if (g->esurf == EGL_NO_SURFACE) {
		seterr(err, errlen, "eglCreateWindowSurface: 0x%x", eglGetError());
		goto fail;
	}
	if (!eglMakeCurrent(g->dpy, g->esurf, g->esurf, g->ctx)) {
		seterr(err, errlen, "eglMakeCurrent: 0x%x", eglGetError());
		goto fail;
	}
	return g;

fail:
	{
		char sub[SW_ERRLEN_MAX] = {0};
		sw_gpu_shutdown(g, sub, SW_ERRLEN_MAX);
		(void)sub;
	}
	return NULL;
}

int sw_gpu_width(const sw_gpu* g) { return g ? g->w : 0; }
int sw_gpu_height(const sw_gpu* g) { return g ? g->h : 0; }
unsigned sw_gpu_visual(const sw_gpu* g) { return g ? g->fourcc : 0; }

int sw_gpu_make_current(sw_gpu* g, char* err, int errlen) {
	if (!g) return -1;
	if (!eglMakeCurrent(g->dpy, g->esurf, g->esurf, g->ctx)) {
		seterr(err, errlen, "eglMakeCurrent: 0x%x", eglGetError());
		return -1;
	}
	return 0;
}

// add_fb registers a locked front BO with KMS at the surface's format.
// Block-linear BOs (NVIDIA renders into modifier 0x03000... buffers) must
// go through drmModeAddFB2WithModifiers — implicit AddFB2 assumes
// pitch-linear. The prime-fd retry covers GBM backends whose bo handles
// are not GEM handles. The BO's own stride/offset are authoritative.
static int try_add_fb(sw_gpu* g, struct gbm_bo* bo, uint32_t handle,
                      uint32_t stride, uint32_t offset, uint64_t modifier,
                      uint32_t* fb) {
	uint32_t handles[4] = { handle, 0, 0, 0 };
	uint32_t pitches[4] = { stride, 0, 0, 0 };
	uint32_t offsets[4] = { offset, 0, 0, 0 };
	uint64_t modifiers[4] = { modifier, 0, 0, 0 };
	if (modifier != DRM_FORMAT_MOD_INVALID && modifier != 0) {
		return drmModeAddFB2WithModifiers(g->fd, (uint32_t)g->w, (uint32_t)g->h,
		                                  g->fourcc, handles, pitches,
		                                  offsets, modifiers, fb,
		                                  DRM_MODE_FB_MODIFIERS);
	}
	return drmModeAddFB2(g->fd, (uint32_t)g->w, (uint32_t)g->h,
	                     g->fourcc, handles, pitches, offsets, fb, 0);
}

static int add_fb(sw_gpu* g, struct gbm_bo* bo, uint32_t* fb, char* err, int errlen) {
	uint32_t handle = gbm_bo_get_handle(bo).u32;
	uint32_t stride = gbm_bo_get_stride(bo);
	uint32_t offset = gbm_bo_get_offset(bo, 0);
	uint64_t modifier = gbm_bo_get_modifier(bo);

	if (try_add_fb(g, bo, handle, stride, offset, modifier, fb) == 0) return 0;
	int first_err = errno;

	int bo_fd = gbm_bo_get_fd(bo);
	uint32_t primed = 0;
	if (bo_fd >= 0 && drmPrimeFDToHandle(g->fd, bo_fd, &primed) == 0) {
		close(bo_fd);
		if (try_add_fb(g, bo, primed, stride, offset, modifier, fb) == 0) return 0;
	} else if (bo_fd >= 0) {
		close(bo_fd);
	}
	seterr(err, errlen,
	       "drmModeAddFB2: %s (fmt=0x%x w=%d h=%d stride=%u offset=%u mod=0x%llx)",
	       strerror(first_err), g->fourcc, g->w, g->h, stride, offset,
	       (unsigned long long)modifier);
	return -1;
}

int sw_gpu_present(sw_gpu* g, char* err, int errlen) {
	if (!g) return -1;
	if (!eglSwapBuffers(g->dpy, g->esurf)) {
		seterr(err, errlen, "eglSwapBuffers: 0x%x", eglGetError());
		return -1;
	}
	struct gbm_bo* bo = gbm_surface_lock_front_buffer(g->gsurf);
	if (!bo) {
		seterr(err, errlen, "gbm_surface_lock_front_buffer failed");
		return -1;
	}
	uint32_t fb = 0;
	if (add_fb(g, bo, &fb, err, errlen) != 0) {
		gbm_surface_release_buffer(g->gsurf, bo);
		return -1;
	}

	if (!g->first_frame) {
		// Take over the CRTC from fbcon (saved for restore on shutdown).
		if (drmModeSetCrtc(g->fd, g->crtc_id, fb, 0, 0, &g->conn_id, 1,
		                   &g->mode) != 0) {
			seterr(err, errlen, "drmModeSetCrtc: %s", strerror(errno));
			drmModeRmFB(g->fd, fb);
			gbm_surface_release_buffer(g->gsurf, bo);
			return -1;
		}
		g->first_frame = 1;
	} else {
		if (drmModePageFlip(g->fd, g->crtc_id, fb,
		                    DRM_MODE_PAGE_FLIP_EVENT, &g->flip_pending) != 0) {
			seterr(err, errlen, "drmModePageFlip: %s", strerror(errno));
			drmModeRmFB(g->fd, fb);
			gbm_surface_release_buffer(g->gsurf, bo);
			return -1;
		}
		g->flip_pending = 1;
		if (drain_flip(g, err, errlen) != 0) {
			drmModeRmFB(g->fd, fb);
			gbm_surface_release_buffer(g->gsurf, bo);
			return -1;
		}
	}

	// The previous BO is no longer scanned: release it.
	if (g->prev_bo) {
		gbm_surface_release_buffer(g->gsurf, g->prev_bo);
		if (g->prev_fb) drmModeRmFB(g->fd, g->prev_fb);
	}
	g->prev_bo = bo;
	g->prev_fb = fb;
	return 0;
}

int sw_gpu_shutdown(sw_gpu* g, char* err, int errlen) {
	if (!g) return 0;
	int rc = 0;
	// Drain the final flip before touching the CRTC (EINTR vs timeout).
	if (g->flip_pending && drain_flip(g, err, errlen) != 0) rc = -1;

	if (g->saved) {
		// Restore the saved CRTC: fbcon's framebuffer returns to scanout.
		if (drmModeSetCrtc(g->fd, g->saved->crtc_id, g->saved->buffer_id,
		                   g->saved->x, g->saved->y, &g->conn_id, 1,
		                   g->saved->mode_valid ? &g->saved->mode : NULL) != 0) {
			seterr(err, errlen, "restore drmModeSetCrtc: %s", strerror(errno));
			rc = -1;
		}
		drmModeFreeCrtc(g->saved);
		g->saved = NULL;
	}

	if (g->prev_bo) {
		gbm_surface_release_buffer(g->gsurf, g->prev_bo);
		if (g->prev_fb) drmModeRmFB(g->fd, g->prev_fb);
		g->prev_bo = NULL;
		g->prev_fb = 0;
	}
	if (g->dpy != EGL_NO_DISPLAY) {
		eglMakeCurrent(g->dpy, EGL_NO_SURFACE, EGL_NO_SURFACE, EGL_NO_CONTEXT);
		if (g->esurf != EGL_NO_SURFACE) eglDestroySurface(g->dpy, g->esurf);
		if (g->ctx != EGL_NO_CONTEXT) eglDestroyContext(g->dpy, g->ctx);
		eglTerminate(g->dpy);
		g->dpy = EGL_NO_DISPLAY;
	}
	if (g->gsurf) { gbm_surface_destroy(g->gsurf); g->gsurf = NULL; }
	if (g->gdev) { gbm_device_destroy(g->gdev); g->gdev = NULL; }
	if (g->fd >= 0) { drmDropMaster(g->fd); close(g->fd); g->fd = -1; }
	free(g);
	return rc;
}

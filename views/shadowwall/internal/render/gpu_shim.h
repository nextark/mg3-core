// sw_gpu_shim.h — thin C shim owning the DRM/GBM/EGL lifecycle for the
// GPU backend (the route the M1 render spike proved). Drawing stays in
// Go through libGLESv2; only the struct-heavy C lifecycle lives here.
#ifndef SW_GPU_SHIM_H
#define SW_GPU_SHIM_H

typedef struct sw_gpu sw_gpu;

// sw_gpu_init opens card_path, asserts DRM master, discovers a connected
// DP/HDMI connector (preferring prefer_w x prefer_h @ 60), creates the GBM
// surface + EGL/GLES2 context and saves the current CRTC for restore.
// Returns NULL with err filled on any failure.
sw_gpu* sw_gpu_init(const char* card_path, int prefer_w, int prefer_h,
                    char* err, int errlen);

int sw_gpu_width(const sw_gpu* g);
int sw_gpu_height(const sw_gpu* g);
unsigned sw_gpu_visual(const sw_gpu* g); // scanout fourcc actually used

// sw_gpu_make_current binds the EGL context for GL calls.
int sw_gpu_make_current(sw_gpu* g, char* err, int errlen);

// sw_gpu_present swaps, locks the front BO, registers it with KMS and flips
// (SetCrtc on the first frame, drmModePageFlip + event drain afterwards),
// then releases the previous BO/FB. The flip event drain paces the loop at
// the display's vblank; EINTR retries, timeout errors out (spike nit).
int sw_gpu_present(sw_gpu* g, char* err, int errlen);

// sw_gpu_shutdown drains any pending flip (EINTR vs timeout), restores the
// saved CRTC (fbcon returns — verified in the spike), and frees everything.
int sw_gpu_shutdown(sw_gpu* g, char* err, int errlen);

#endif

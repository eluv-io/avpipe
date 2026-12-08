//go:build ignore

#include "renderer.h"
#include "smartfeed_augmentor.h"
#include <dlfcn.h>
#include <stdio.h>
#include <stdlib.h>
#include <libavutil/pixfmt.h>

typedef struct {
    void *library;
    sfa_node *node;
    sfa_status (*augment)(sfa_node *, sfa_image *, const sfa_frame_metadata *);
    const char *(*last_error)(sfa_node *);
    void (*destroy)(sfa_node *);
} tgi_renderer;

static int tgi_render(void *opaque, uint8_t *planes[3], const int strides[3], int width, int height, const aug_metadata *m)
{
    tgi_renderer *r=opaque;
    sfa_image image={0};
    image.width=width;image.height=height;
    for (int i=0;i<3;i++) { image.plane[i]=planes[i];image.stride[i]=strides[i]; }
    sfa_frame_metadata metadata={0};
    metadata.json=m->json;metadata.json_len=m->json_len;
    metadata.mask=m->mask;metadata.mask_width=m->width;metadata.mask_height=m->height;metadata.mask_stride=m->width;
    sfa_status status=r->augment(r->node,&image,&metadata);
    /* Fail closed: damaged pixels never reach filters or encoders. */
    return status==SFA_OK || status==SFA_UNMODIFIED ? 0 : -1;
}

static const char *tgi_render_error(void *opaque)
{
    tgi_renderer *r=opaque;
    return r->last_error(r->node);
}

static void tgi_render_destroy(void *opaque)
{
    tgi_renderer *r=opaque;
    if (!r) return;
    if (r->node && r->destroy) r->destroy(r->node);
    if (r->library) dlclose(r->library);
    free(r);
}

int tgi_renderer_create(const aug_config *config, aug_renderer *out, char *error, size_t capacity)
{
    tgi_renderer *r=calloc(1,sizeof(*r));
    if (!r) { snprintf(error,capacity,"allocate TGI renderer");return -1; }
    r->library=dlopen(config->library,RTLD_NOW|RTLD_LOCAL);
    if (!r->library) { snprintf(error,capacity,"load TGI library: %s",dlerror());goto fail; }
    uint32_t (*abi)(void);
    sfa_status (*init)(const sfa_init_params *,sfa_node **);
#define TGI_LOAD(target,name) do { \
    *(void **)(&(target))=dlsym(r->library,name); \
    if (!(target)) { snprintf(error,capacity,"missing TGI symbol %s",name);goto fail; } \
} while (0)
    TGI_LOAD(abi,"sfa_abi_version");TGI_LOAD(init,"sfa_init");
    TGI_LOAD(r->augment,"sfa_augment");TGI_LOAD(r->last_error,"sfa_last_error");TGI_LOAD(r->destroy,"sfa_destroy");
#undef TGI_LOAD
    if (abi()!=SFA_ABI_VERSION) { snprintf(error,capacity,"TGI ABI mismatch");goto fail; }
    sfa_creative creatives[32]={{0}};
    for (int i=0;i<config->n_creatives;i++) {
        const aug_creative *c=&config->creatives[i];
        creatives[i]=(sfa_creative){.name=c->name,.bgra=c->bgra,.width=c->width,.height=c->height,.stride=c->width*4};
    }
    sfa_init_params params={0};
    params.cuda_device=config->cuda_device;params.fps=(double)config->fps_num/config->fps_den;
    params.creatives=creatives;params.n_creatives=config->n_creatives;
    if (init(&params,&r->node)!=SFA_OK) { snprintf(error,capacity,"TGI initialization failed");goto fail; }
    *out=(aug_renderer){.instance=r,.pixel_format=AV_PIX_FMT_YUV420P,.require_bt709=1,.require_progressive=1,.process=tgi_render,.error=tgi_render_error,.destroy=tgi_render_destroy};
    return 0;
fail:
    tgi_render_destroy(r);
    return -1;
}

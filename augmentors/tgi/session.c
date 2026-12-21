//go:build ignore

#include "session.h"
#include <dlfcn.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <stdarg.h>
#include <libavutil/frame.h>
#include <libavutil/time.h>

struct tgi_session {
    uintptr_t handle;
    aug_query_f query;
    const aug_config *config;
    char error[1024];
    void *library;
    sfa_node *node;
    sfa_syncer *syncer;
    uint32_t (*abi)(void);
    const char *(*build)(void);
    sfa_status (*init)(const sfa_init_params *, sfa_node **);
    sfa_status (*augment)(sfa_node *, sfa_image *, const sfa_frame_metadata *);
    sfa_status (*render_stats)(sfa_node *, sfa_stats *);
    const char *(*render_error)(sfa_node *);
    void (*destroy)(sfa_node *);
    sfa_status (*sync_init)(const sfa_syncer_params *, sfa_syncer **);
    sfa_status (*push_document)(sfa_syncer *, const char *, int32_t, const char *);
    sfa_status (*push_frame)(sfa_syncer *, const sfa_image *, int64_t, const char *, int32_t, const char *, sfa_sync_result *);
    sfa_status (*sync_stats)(sfa_syncer *, sfa_syncer_stats *);
    const char *(*sync_error)(sfa_syncer *);
    void (*sync_destroy)(sfa_syncer *);
    int fixed, published, seen_frame;
    int64_t locked_offset, previous_frame_number, last_report_us;
    tgi_session_stats stats;
};
static int tgi_session_fail(tgi_session *p, const char *format, ...) {
    va_list args;va_start(args,format);vsnprintf(p->error,sizeof(p->error),format,args);va_end(args);
    return AUG_ERROR;
}
static void tgi_session_log(int level, const char *message, void *unused) {
    (void)unused;
    if (level>=SFA_LOG_INFO) fprintf(stderr,"[tgi:%d] %s\n",level,message);
}
static int tgi_session_start_sync(tgi_session *p) {
    sfa_syncer_params sync={0};
    sync.fps=((double)p->config->fps_num/p->config->fps_den);sync.scan=SFA_PROGRESSIVE;sync.log_cb=tgi_session_log;
    sfa_status rc=p->sync_init(&sync,&p->syncer);
    if (rc!=SFA_OK) return tgi_session_fail(p,"TGI syncer init: status %d",rc);
    return 0;
}
static void tgi_session_stop_sync(tgi_session *p) {
    if (!p->syncer) return;
    sfa_syncer_stats s={0};p->sync_stats(p->syncer,&s);
#define ADD(field) p->stats.sync.field+=s.field
    ADD(frames_seen);ADD(frames_before_first_document);ADD(frames_out_of_sequence);
    ADD(documents_used);ADD(documents_unusable);ADD(offsets_reported);ADD(push_time_us_total);
#undef ADD
    if (s.push_time_us_max>p->stats.sync.push_time_us_max) p->stats.sync.push_time_us_max=s.push_time_us_max;
    p->sync_destroy(p->syncer);p->syncer=NULL;
}
static int tgi_session_load_sdk(tgi_session *p, aug_config *c) {
    p->library=dlopen(c->library,RTLD_NOW|RTLD_LOCAL);
    if (!p->library) return tgi_session_fail(p,"load TGI library: %s",dlerror());
#define LOAD(field,symbol) do { *(void **)(&p->field)=dlsym(p->library,symbol); if (!p->field) return tgi_session_fail(p,"missing TGI symbol %s",symbol); } while(0)
    LOAD(abi,"sfa_abi_version"); LOAD(build,"sfa_build_info");
    if (p->abi()!=SFA_ABI_VERSION) return tgi_session_fail(p,"TGI ABI %u, expected %d",p->abi(),SFA_ABI_VERSION);
    if (c->mode!=1) {
        LOAD(init,"sfa_init"); LOAD(augment,"sfa_augment"); LOAD(destroy,"sfa_destroy");
        LOAD(render_stats,"sfa_get_stats"); LOAD(render_error,"sfa_last_error");
    }
    if (c->mode!=2) {
        LOAD(sync_init,"sfa_syncer_init"); LOAD(push_document,"sfa_syncer_push_document");
        LOAD(push_frame,"sfa_syncer_push_frame"); LOAD(sync_destroy,"sfa_syncer_destroy");
        LOAD(sync_stats,"sfa_syncer_get_stats"); LOAD(sync_error,"sfa_syncer_last_error");
    }
#undef LOAD
    if (c->mode!=1) {
    sfa_init_params render={0}; render.cuda_device=c->cuda_device;
    render.fps=((double)p->config->fps_num/p->config->fps_den); sfa_creative creatives[32]={0};
    for (int i=0;i<c->n_creatives;i++) {
        const aug_creative *v=&c->creatives[i];
        creatives[i]=(sfa_creative){.name=v->name,.bgra=v->bgra,.width=v->width,.height=v->height,.stride=v->width*4};
    }
    render.creatives=creatives; render.n_creatives=c->n_creatives; render.log_cb=tgi_session_log;
    sfa_status rc=p->init(&render,&p->node);
    if (rc!=SFA_OK) return tgi_session_fail(p,"TGI renderer init: status %d",rc);
    }
    return c->mode==2?0:tgi_session_start_sync(p);
}

tgi_session *tgi_session_create(const aug_config *config, aug_query_f query, uintptr_t handle, char *error, size_t capacity) {
    tgi_session *p=calloc(1,sizeof(*p));
    if (!p) {snprintf(error,capacity,"allocate TGI session");return NULL;}
    p->config=config;p->query=query;p->handle=handle;
    if (!query || tgi_session_load_sdk(p,(aug_config *)config)<0) {
        snprintf(error,capacity,"%s",p->error[0]?p->error:"missing metadata callback");tgi_session_destroy(p);return NULL;
    }
    return p;
}
int tgi_session_process(tgi_session *p, AVFrame *f, int64_t pts90k, int64_t frame_number, volatile int *cancelled, tgi_result *out) {
    if (cancelled && *cancelled) return AUG_CANCELLED;
    sfa_image image={0};image.width=f->width;image.height=f->height;
    for (int i=0;i<3;i++) {image.plane[i]=f->data[i];image.stride[i]=f->linesize[i];}
    tgi_result result={0};result.augment_status=-1;result.pts90k=pts90k;result.frame_number=frame_number;
    if (p->config->mode!=2 && p->seen_frame && result.frame_number<=p->previous_frame_number) {
        // A repeated/reset frame timeline invalidates the fixed anchor.
        p->fixed=0;p->published=0;
        tgi_session_stop_sync(p);
        aug_request reset={.operation=AUG_RESET_DOCUMENTS,.source_pts90k=pts90k};aug_metadata unused={0};
        int rc=p->query(p->handle,&reset,&unused);
        if (rc<0) return rc;
        if (tgi_session_start_sync(p)<0) return -1;
    }
    p->previous_frame_number=result.frame_number;p->seen_frame=1;
    int ready;int64_t began;
    if (p->fixed || p->config->mode==2) {
        result.sync_status=TGI_FIXED_OFFSET; // Host FIXED_OFFSET: no fingerprint verification this frame.
        result.offset_pictures=p->locked_offset;
    } else {
        aug_metadata doc={0};
        aug_request request={.operation=AUG_NEXT_DOCUMENT};
        while ((ready=p->query(p->handle,&request,&doc))==AUG_READY) {
            if (cancelled && *cancelled) return AUG_CANCELLED;
            sfa_status rc=p->push_document(p->syncer,doc.json,doc.json_len,doc.key);
            if (rc!=SFA_OK) return tgi_session_fail(p,"sync document: status %d: %s",rc,p->sync_error(p->syncer));
        }
        if (ready==AUG_CANCELLED) return AUG_CANCELLED;
        if (ready<0) return tgi_session_fail(p,"metadata arrival callback failed");
        sfa_sync_result sync={0};began=av_gettime_relative();
        result.sync_status=p->push_frame(p->syncer,&image,result.frame_number,NULL,0,NULL,&sync);
        result.sync_us=av_gettime_relative()-began;
        result.offset_pictures=sync.offset_pictures;
        memcpy(result.key,sync.document_key,sizeof(result.key));
    }
    p->stats.frames++;
    if (result.sync_status==SFA_NO_OFFSET) p->stats.unsynced++;
    else if (result.sync_status==SFA_NEW_OFFSET || result.sync_status==SFA_OFFSET_UNCHANGED || p->fixed || p->config->mode==2) {
        if (result.sync_status==SFA_NEW_OFFSET) {
            p->stats.offsets++;
            // A change may arrive before its first usable document.
            p->published=0;
        }
        aug_metadata m={0};
        aug_request request={.operation=AUG_SELECT_METADATA,.fixed=p->fixed,.video_frame=result.frame_number,.source_pts90k=pts90k,.key=result.key};
        if (result.key[0] || p->fixed || p->config->mode==2) {
            ready=p->query(p->handle,&request,&m);
            if (ready==AUG_CANCELLED) return AUG_CANCELLED;
            if (ready<0) return tgi_session_fail(p,"metadata lookup callback failed");
            result.metadata_found=ready==AUG_READY;
            if (result.metadata_found) memcpy(result.key,m.key,sizeof(result.key));
        }
        if (result.metadata_found) {
            if (result.sync_status==SFA_NEW_OFFSET && m.has_frame)
                fprintf(stderr,"TGI sync video_frame=%lld source_pts90k=%lld sdk_offset=%lld document=%s metadata_frame=%llu\n",(long long)frame_number,(long long)pts90k,(long long)result.offset_pictures,m.key,(unsigned long long)m.frame_index);
            if (p->config->mode==1 && !p->fixed && m.has_frame) {
                int64_t now=av_gettime_relative();
                if (!p->published || now-p->last_report_us>=10*AV_TIME_BASE) {
                    aug_request report={.operation=p->published?AUG_CONFIRM_SYNC:AUG_PUBLISH_SYNC,
                                        .source_pts90k=pts90k,.metadata_frame=m.frame_index};
                    aug_metadata unused={0};
                    int rc=p->query(p->handle,&report,&unused);
                    if (rc<0) return rc;
                    p->published=1;
                    p->last_report_us=now;
                }
            }
            if (p->config->mode!=2 && p->config->sync_mode==2 && !p->fixed) {
                p->locked_offset=result.offset_pictures;p->fixed=1;
                tgi_session_stop_sync(p);
            }
            if (p->config->mode==1) {p->stats.unmodified++;*out=result;return 0;}
            int rc=av_frame_make_writable(f);
            if (rc<0) return tgi_session_fail(p,"make frame writable: %d",rc);
            for (int i=0;i<3;i++) {image.plane[i]=f->data[i];image.stride[i]=f->linesize[i];}
            sfa_stats before={0},after={0};p->render_stats(p->node,&before);
            sfa_frame_metadata metadata={.json=m.json,.json_len=m.json_len,.mask=m.mask,.mask_width=m.width,.mask_height=m.height,.mask_stride=m.width};
            began=av_gettime_relative();result.augment_status=p->augment(p->node,&image,&metadata);
            result.augment_us=av_gettime_relative()-began;p->render_stats(p->node,&after);
            result.placements_drawn=after.augmented_placements-before.augmented_placements;
            if (result.augment_status!=SFA_OK && result.augment_status!=SFA_UNMODIFIED)
                return tgi_session_fail(p,"augment: status %d: %s",result.augment_status,p->render_error(p->node));
            if (result.augment_status==SFA_OK) p->stats.augmented++;else p->stats.unmodified++;
        } else p->stats.missing++;
    } else return tgi_session_fail(p,"sync frame: status %d: %s",result.sync_status,p->sync_error(p->syncer));
    *out=result;
    return 0;
}
void tgi_session_get_stats(tgi_session *p, tgi_session_stats *out) {
    *out=p->stats;
    if (p->syncer) {
        sfa_syncer_stats s={0};p->sync_stats(p->syncer,&s);
#define ADD(field) out->sync.field+=s.field
        ADD(frames_seen);ADD(frames_before_first_document);ADD(frames_out_of_sequence);
        ADD(documents_used);ADD(documents_unusable);ADD(offsets_reported);ADD(push_time_us_total);
#undef ADD
        if (s.push_time_us_max>out->sync.push_time_us_max) out->sync.push_time_us_max=s.push_time_us_max;
    }
    if (p->node) p->render_stats(p->node,&out->render);
}

const char *tgi_session_error(tgi_session *p) {return p->error;}
const char *tgi_session_build(tgi_session *p) {return p->build();}
void tgi_session_destroy(tgi_session *p) {
    if (!p) return;
    if (p->syncer && p->sync_destroy) p->sync_destroy(p->syncer);
    if (p->node && p->destroy) p->destroy(p->node);
    if (p->library) dlclose(p->library);
    free(p);
}

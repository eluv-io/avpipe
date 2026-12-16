/* Deterministic API test double, not TGI's fingerprint algorithm or renderer.
 * Documents carry test_frame; video frame numbering may have any origin.
 * Refuses cross-thread SDK use, acquires after four frames, and changes offset
 * at frame 15. The real GPU library is tested separately on Linux/NVIDIA. */
#include "smartfeed_augmentor.h"
#include "smartfeed_syncer.h"
#include <pthread.h>
#include <stdlib.h>
#include <string.h>
#include <stdio.h>

struct sfa_node {pthread_t owner;sfa_stats stats;};
typedef struct {long long frame;char key[64];} document;
struct sfa_syncer {pthread_t owner;sfa_syncer_stats stats;document docs[8192];int count;int64_t first,last;};
uint32_t sfa_abi_version(void) {
#ifdef TEST_ABI
 return TEST_ABI;
#else
 return SFA_ABI_VERSION;
#endif
}
const char *sfa_build_info(void){return "TEST ONLY sync/renderer ABI 2 (no fingerprint matching, no CUDA)";}
sfa_status sfa_init(const sfa_init_params *p,sfa_node **out){
 if(!p||p->fps<=0||p->n_creatives<=0)return SFA_INVALID;
 *out=calloc(1,sizeof(**out));if(!*out)return SFA_INTERNAL;
 (*out)->owner=pthread_self();return SFA_OK;
}
sfa_status sfa_syncer_init(const sfa_syncer_params *p,sfa_syncer **out){
 if(!p||p->fps<=0||p->scan!=SFA_PROGRESSIVE)return SFA_INVALID;
 *out=calloc(1,sizeof(**out));if(!*out)return SFA_INTERNAL;
 (*out)->owner=pthread_self();return SFA_OK;
}
sfa_status sfa_syncer_push_document(sfa_syncer *s,const char *json,int32_t len,const char *key){
 if(!pthread_equal(s->owner,pthread_self()))return SFA_INTERNAL;
 if(s->count>=8192||!json||len<=0||!key||strlen(key)>63)return SFA_INVALID;
 char *copy=malloc((size_t)len+1);if(!copy)return SFA_INTERNAL;
 memcpy(copy,json,len);copy[len]=0;
 const char *label=strstr(copy,"\"test_frame\"");long long frame=0;
 if(!label||sscanf(strchr(label,':')+1,"%lld",&frame)!=1){free(copy);s->stats.documents_unusable++;return SFA_INVALID;}
 s->docs[s->count].frame=frame;strcpy(s->docs[s->count].key,key);s->count++;
 s->stats.documents_used++;free(copy);return SFA_OK;
}
sfa_status sfa_syncer_push_frame(sfa_syncer *s,const sfa_image *f,int64_t number,const char *json,int32_t len,const char *key,sfa_sync_result *out){
 (void)json;(void)len;(void)key;
 if(!pthread_equal(s->owner,pthread_self()))return SFA_INTERNAL;
 if(!f||!f->plane[0]||!f->plane[1]||!f->plane[2]||f->width<=0||f->stride[0]<f->width)return SFA_INVALID;
 if(!s->stats.frames_seen)s->first=number;
 else if(number!=s->last+1)s->stats.frames_out_of_sequence++;
 s->last=number;s->stats.frames_seen++;
#ifdef TEST_FAIL_AFTER_ACQUISITION
 if(s->stats.frames_seen>5)return SFA_INTERNAL;
#endif
 if(!s->count)s->stats.frames_before_first_document++;
 memset(out,0,sizeof(*out));
 int64_t ordinal=number-s->first;
#ifdef TEST_NEVER_SYNC
 return SFA_NO_OFFSET;
#endif
 if(ordinal<4)return SFA_NO_OFFSET;
 int changed=ordinal>=15;
 out->offset_pictures=changed?1:0;
 long long target=(long long)ordinal+changed;
 for(int i=0;i<s->count;i++)if(s->docs[i].frame==target){strcpy(out->document_key,s->docs[i].key);break;}
 if(ordinal==4||ordinal==15){s->stats.offsets_reported++;return SFA_NEW_OFFSET;}
 return SFA_OFFSET_UNCHANGED;
}
sfa_status sfa_augment(sfa_node *n,sfa_image *f,const sfa_frame_metadata *m){
 if(!pthread_equal(n->owner,pthread_self()))return SFA_INTERNAL;
 n->stats.frames_seen++;
 if(!m||!m->json||m->json_len<=0)return SFA_INVALID;
 char *copy=malloc((size_t)m->json_len+1);if(!copy)return SFA_INTERNAL;
 memcpy(copy,m->json,m->json_len);copy[m->json_len]=0;
 int damaged=strstr(copy,"\"test_damage\":true")!=NULL;free(copy);
 if(damaged){f->plane[0][0]=1;n->stats.frames_failed++;return SFA_FRAME_DAMAGED;}
 if(!m->mask){n->stats.frames_unmodified++;n->stats.skipped_no_mask++;return SFA_UNMODIFIED;}
 if(m->mask_width!=2||m->mask_height!=2||m->mask_stride!=2)return SFA_INVALID;
 for(int y=0;y<8&&y<f->height;y++)memset(f->plane[0]+y*f->stride[0],m->mask[0],8);
 n->stats.frames_augmented++;n->stats.augmented_placements++;return SFA_OK;
}
sfa_status sfa_get_stats(sfa_node *n,sfa_stats *out){if(!pthread_equal(n->owner,pthread_self()))return SFA_INTERNAL;*out=n->stats;return SFA_OK;}
sfa_status sfa_syncer_get_stats(sfa_syncer *s,sfa_syncer_stats *out){if(!pthread_equal(s->owner,pthread_self()))return SFA_INTERNAL;*out=s->stats;return SFA_OK;}
const char *sfa_last_error(sfa_node *n){(void)n;return "test renderer failure";}
const char *sfa_syncer_last_error(sfa_syncer *s){(void)s;return "test syncer failure";}
void sfa_destroy(sfa_node *n){if(n&&!pthread_equal(n->owner,pthread_self()))abort();free(n);}
void sfa_syncer_destroy(sfa_syncer *s){if(s&&!pthread_equal(s->owner,pthread_self()))abort();free(s);}

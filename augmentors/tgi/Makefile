#
# Build the TGI augmentor sample (sample.c).
#
# FFmpeg is found with pkg-config, as in the rest of avpipe: source
# init-env.sh first, or set PKG_CONFIG_PATH to $(FFMPEG_DIST)/lib/pkgconfig.
#
# libsfa_node.so is not in git (*.so is ignored). Copy it here, or point
# SFA_LIB_DIR at the directory that has it:
#   make SFA_LIB_DIR=../../augmentors.bkp/tgi
#

CC          ?= cc
SFA_LIB_DIR ?= .
FFMPEG_PKGS := libavformat libavcodec libavutil libswscale
comma       := ,

FFMPEG_CFLAGS := $(shell pkg-config --cflags $(FFMPEG_PKGS) 2>/dev/null)
FFMPEG_LIBS   := $(shell pkg-config --libs $(FFMPEG_PKGS) 2>/dev/null)
FFMPEG_LIBDIR := $(shell pkg-config --variable=libdir libavformat 2>/dev/null)

CFLAGS  ?= -O2 -g
CFLAGS  += -std=c11 -Wall -Wextra $(FFMPEG_CFLAGS)
# Find libsfa_node.so next to the binary, or in SFA_LIB_DIR, and the FFmpeg
# libraries where pkg-config found them, without needing LD_LIBRARY_PATH.
LDFLAGS += -L$(SFA_LIB_DIR) -Wl,-rpath,'$$ORIGIN' \
           -Wl,-rpath,$(abspath $(SFA_LIB_DIR)) \
           $(if $(FFMPEG_LIBDIR),-Wl$(comma)-rpath$(comma)$(FFMPEG_LIBDIR))
LDLIBS  += -lsfa_node $(FFMPEG_LIBS)

.PHONY: all clean check-deps

all: sample

sample: sample.c smartfeed_augmentor.h | check-deps
	$(CC) $(CFLAGS) $< -o $@ $(LDFLAGS) $(LDLIBS)

check-deps:
	@pkg-config --exists $(FFMPEG_PKGS) || \
	  { echo "FFmpeg not found by pkg-config: source init-env.sh or set PKG_CONFIG_PATH"; exit 1; }
	@test -f $(SFA_LIB_DIR)/libsfa_node.so || \
	  { echo "$(SFA_LIB_DIR)/libsfa_node.so not found: copy it here or set SFA_LIB_DIR"; exit 1; }

clean:
	rm -f sample

.PHONY: noop check-noop
noop:
	$(MAKE) -C noop all

check-noop:
	$(MAKE) -C noop check

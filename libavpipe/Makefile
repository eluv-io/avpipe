TOP_DIR ?= $(shell pwd)
SRCS=avpipe_xc.c \
    avpipe_utils.c \
    avpipe_format.c \
    avpipe_codec.c \
    avpipe_filters.c \
    avpipe_overlay.c \
    avpipe_io.c \
    avpipe_mux.c \
    avpipe_level.c \
    avpipe_udp_thread.c \
    avpipe_copy_mpegts.c \
    avpipe_anc.c \
    scte35.c

BINDIR=bin
LIBDIR=lib
INCDIR=include

GIT_VERSION := "$(shell git describe --abbrev=4 --dirty --always --tags)"

OSNAME := $(shell uname -s)

INCDIRS=-I${FFMPEG_DIST}/include -I../utils/include -Iinclude

OBJS=$(SRCS:%.c=$(BINDIR)/%.o) $(BINDIR)/augmentor.o $(BINDIR)/tgi_renderer.o $(BINDIR)/tgi_session.o

ifdef AVP_VERSION
VERSION := $(AVP_VERSION)
else
VERSION := $(GIT_VERSION)
endif

FLAGS=-O0 -ggdb -Wall -fPIC -DVERSION=\"$(VERSION)\"

.PHONY: all test clean

all: avpipelib install

install:
	@echo "VERSION=" $(VERSION)
	@(if [ ! -d $(TOP_DIR)/../$(LIBDIR) ]; then mkdir $(TOP_DIR)/../$(LIBDIR); fi)
	@echo Installing avpipelib
	@cp $(LIBDIR)/* $(TOP_DIR)/../$(LIBDIR)
	@(if [ ! -d $(TOP_DIR)/../$(INCDIR) ]; then mkdir $(TOP_DIR)/../$(INCDIR); fi)
	@echo Installing includes
	@cp $(INCDIR)/* $(TOP_DIR)/../$(INCDIR)
	@cp ../augmentors/augmentor.h $(TOP_DIR)/../$(INCDIR)/augmentor.h

avpipelib: $(OBJS)
	@(if [ ! -d $(LIBDIR) ]; then mkdir $(LIBDIR); fi)
	@echo Making avpipelib
	@ar cr $(LIBDIR)/libavpipe.a $?
	@ranlib $(LIBDIR)/libavpipe.a

$(BINDIR)/%.o: src/%.c
	@(if [ ! -d $(BINDIR) ]; then mkdir $(BINDIR); fi)
	@echo "Compiling " $<
	gcc ${FLAGS} ${INCDIRS} -c $< -o $@

test:
	@$(MAKE) -C test

clean:
	@rm -rf $(BINDIR) $(LIBDIR)
	@$(MAKE) -C test clean

tags:
	ctags -R . ../../elv-toolchain/FFmpeg/FFmpeg ../utils

check-env:
ifndef FFMPEG_DIST
  $(error FFMPEG_DIST is undefined)
endif


$(BINDIR)/augmentor.o: ../augmentors/augmentor.c ../augmentors/augmentor.h ../augmentors/tgi/session.h
	@mkdir -p $(BINDIR)
	gcc ${FLAGS} ${INCDIRS} -c $< -o $@

$(BINDIR)/tgi_renderer.o: ../augmentors/tgi/renderer.c ../augmentors/tgi/renderer.h ../augmentors/tgi/smartfeed_augmentor.h $(wildcard ../augmentors/tgi/sdk/*.h)
	@mkdir -p $(BINDIR)
	gcc ${FLAGS} ${INCDIRS} -c $< -o $@

$(BINDIR)/tgi_session.o: ../augmentors/tgi/session.c ../augmentors/tgi/session.h $(wildcard ../augmentors/tgi/sdk/*.h)
	@mkdir -p $(BINDIR)
	gcc ${FLAGS} ${INCDIRS} -c $< -o $@

$(OBJS): include/avpipe_xc.h ../augmentors/augmentor.h

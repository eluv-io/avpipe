# One Go live replay sample; FFmpeg/SDK work stays in its native C pipeline.
GO ?= go
FFMPEG_PKGS := libavformat libavcodec libavutil libavfilter

.PHONY: all sample clean check-deps noop check-noop
all: sample

sample: check-deps
	@mkdir -p ../../bin
	$(GO) build -o ../../bin/tgi-sample ./sample

check-deps:
	@pkg-config --exists $(FFMPEG_PKGS) || \
	  { echo "FFmpeg not found: set PKG_CONFIG_PATH to your FFmpeg installation"; exit 1; }

clean:
	rm -f ../../bin/tgi-sample

noop:
	$(MAKE) -C noop all

check-noop:
	$(MAKE) -C noop check

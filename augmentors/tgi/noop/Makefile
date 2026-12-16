CC ?= cc
CFLAGS ?= -O2 -g
NOOP_CFLAGS := -std=c11 -Wall -Wextra -fPIC -fvisibility=hidden

ifeq ($(shell uname -s),Darwin)
LIBRARY := libsfa_node_noop.dylib
SHARED_FLAGS := -dynamiclib -Wl,-install_name,@rpath/$(LIBRARY)
TEST_RPATH := -Wl,-rpath,@loader_path
else
LIBRARY := libsfa_node_noop.so
SHARED_FLAGS := -shared -Wl,-soname,$(LIBRARY)
TEST_RPATH := -Wl,-rpath,'$$ORIGIN'
endif

.PHONY: all check clean
all: $(LIBRARY) sfa_augment_one_frame

$(LIBRARY): smartfeed_noop.c ../smartfeed_augmentor.h $(wildcard ../sdk/*.h)
	$(CC) $(CPPFLAGS) $(CFLAGS) $(NOOP_CFLAGS) $(SHARED_FLAGS) $< -o $@ $(LDFLAGS) $(LDLIBS)

sfa_augment_one_frame: ../augment_one_frame.c ../smartfeed_augmentor.h $(wildcard ../sdk/*.h) $(LIBRARY)
	$(CC) $(CPPFLAGS) $(CFLAGS) -std=c11 -Wall -Wextra $< -o $@ -L. -lsfa_node_noop $(TEST_RPATH) $(LDFLAGS) $(LDLIBS)

check: all
	./sfa_augment_one_frame --noop

clean:
	rm -f libsfa_node_noop.dylib libsfa_node_noop.so sfa_augment_one_frame

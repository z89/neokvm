# Native tests for firmware/keys/core, built with the host compiler.
CC ?= cc
CFLAGS := -std=c11 -Wall -Wextra -Werror -O1 -g -I../core -I.
OUT := out
SRCS := ../core/keys_frame.c ../core/keys_core.c fake_port.c test_main.c
HDRS := ../core/keys_frame.h ../core/keys_core.h fake_port.h

.PHONY: all test sim clean
all: test

$(OUT)/keys_test: $(SRCS) $(HDRS)
	@mkdir -p $(OUT)
	$(CC) $(CFLAGS) -o $@ $(SRCS)

test: $(OUT)/keys_test
	./$(OUT)/keys_test

sim: $(OUT)/keys_sim

$(OUT)/keys_sim: ../core/keys_frame.c ../core/keys_core.c sim_main.c $(HDRS)
	@mkdir -p $(OUT)
	$(CC) $(CFLAGS) -o $@ ../core/keys_frame.c ../core/keys_core.c sim_main.c

clean:
	rm -rf $(OUT)

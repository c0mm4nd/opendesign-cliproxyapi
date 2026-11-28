package main

/*
#include <stdint.h>
#include <stdlib.h>

typedef struct {
    void *ptr;
    size_t len;
} cliproxy_buffer;

typedef int (*plugin_call_fn)(char *, uint8_t *, size_t, cliproxy_buffer *);
typedef void (*plugin_free_fn)(void *, size_t);
typedef void (*plugin_shutdown_fn)(void);

typedef struct {
    uint32_t abi_version;
    void *host_ctx;
    int (*call)(void *, const char *, const uint8_t *, size_t, cliproxy_buffer *);
    void (*free_buffer)(void *, size_t);
} cliproxy_host_api;

typedef struct {
    uint32_t abi_version;
    plugin_call_fn call;
    plugin_free_fn free_buffer;
    plugin_shutdown_fn shutdown;
} cliproxy_plugin_api;

extern int openDesignPluginCall(char *, uint8_t *, size_t, cliproxy_buffer *);
extern void openDesignPluginFree(void *, size_t);
extern void openDesignPluginShutdown(void);
*/
import "C"

import "unsafe"

const abiVersion = 1
const maxRPCBytes = 1<<31 - 1

func main() {}

//export cliproxy_plugin_init
func cliproxy_plugin_init(host *C.cliproxy_host_api, api *C.cliproxy_plugin_api) C.int {
	if host == nil || host.abi_version != abiVersion || api == nil {
		return 1
	}
	api.abi_version = abiVersion
	api.call = C.plugin_call_fn(C.openDesignPluginCall)
	api.free_buffer = C.plugin_free_fn(C.openDesignPluginFree)
	api.shutdown = C.plugin_shutdown_fn(C.openDesignPluginShutdown)
	return 0
}

//export openDesignPluginCall
func openDesignPluginCall(method *C.char, request *C.uint8_t, length C.size_t, response *C.cliproxy_buffer) C.int {
	if response == nil {
		return 1
	}
	response.ptr = nil
	response.len = 0

	var output []byte
	if method == nil || length > maxRPCBytes {
		output = errorEnvelope("invalid_request", "Invalid plugin RPC request", 400)
	} else {
		var input []byte
		if length > 0 && request != nil {
			input = C.GoBytes(unsafe.Pointer(request), C.int(length))
		}
		output = dispatch(C.GoString(method), input)
	}

	response.ptr = C.CBytes(output)
	response.len = C.size_t(len(output))
	return 0
}

//export openDesignPluginFree
func openDesignPluginFree(pointer unsafe.Pointer, _ C.size_t) {
	C.free(pointer)
}

//export openDesignPluginShutdown
func openDesignPluginShutdown() {
	stopRelay()
}

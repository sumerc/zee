#include "ggml_graph.hpp"

// parakeet_capi_free releases the model. Only the C++ API exposes shutdown.
extern "C" void zee_parakeet_shutdown_backend() {
    pk::shutdown_backend();
}

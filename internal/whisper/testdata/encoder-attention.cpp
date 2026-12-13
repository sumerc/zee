// Include the implementation to exercise the real encoder graph with
// synthetic weights and a CPU backend. Only this test opts in to padding.
#include "whisper.cpp"

static void check_mask(const ggml_tensor * mask, int valid_keys) {
    const auto masked = ggml_fp32_to_fp16(-INFINITY);
    std::vector<ggml_fp16_t> data(ggml_nelements(mask));
    ggml_backend_tensor_get(mask, data.data(), 0, ggml_nbytes(mask));
    for (int64_t i = 0; i < mask->ne[1]; ++i) {
        auto row = data.begin() + i*mask->ne[0];
        GGML_ASSERT(std::all_of(row, row + valid_keys, [](ggml_fp16_t v) { return v == 0; }));
        GGML_ASSERT(std::all_of(row + valid_keys, row + mask->ne[0], [masked](ggml_fp16_t v) { return v == masked; }));
    }
}

int main() {
    constexpr int width = 128;
    constexpr int layers = 2;
    constexpr int unaligned = 769;
    constexpr int aligned = 832;

    ggml_backend_ptr backend { ggml_backend_init_by_type(GGML_BACKEND_DEVICE_TYPE_CPU, nullptr) };
    GGML_ASSERT(backend);

    whisper_context ctx;
    ctx.params = whisper_context_default_params();
    ctx.params.use_gpu = false;
    ctx.params.flash_attn = true;
    ctx.model.hparams.n_audio_ctx = aligned;
    ctx.model.hparams.n_audio_state = width;
    ctx.model.hparams.n_audio_head = 2;
    ctx.model.hparams.n_audio_layer = layers;

    ggml_context_ptr weights { ggml_init({ 7*ggml_tensor_overhead(), nullptr, true }) };
    GGML_ASSERT(weights);
    ctx.model.e_pe = ggml_new_tensor_2d(weights.get(), GGML_TYPE_F32, width, aligned);
    auto * scale = ggml_new_tensor_1d(weights.get(), GGML_TYPE_F32, width);
    auto * bias = ggml_new_tensor_1d(weights.get(), GGML_TYPE_F32, width);
    auto * identity = ggml_new_tensor_2d(weights.get(), GGML_TYPE_F32, width, width);
    auto * zero = ggml_new_tensor_2d(weights.get(), GGML_TYPE_F32, width, width);
    auto * init_input = ggml_new_tensor_2d(weights.get(), GGML_TYPE_F32, unaligned, width);
    auto * rectangular_mask = ggml_new_tensor_2d(weights.get(), GGML_TYPE_F16, 8, 5);
    ggml_backend_buffer_ptr weights_buffer { ggml_backend_alloc_ctx_tensors(weights.get(), backend.get()) };
    GGML_ASSERT(weights_buffer);
    ggml_backend_buffer_clear(weights_buffer.get(), 0);

    std::vector<float> ones(width, 1.0f);
    ggml_backend_tensor_set(scale, ones.data(), 0, ggml_nbytes(scale));
    std::vector<float> diagonal(width*width, 0.0f);
    for (int i = 0; i < width; ++i) {
        diagonal[i*width + i] = 1.0f;
    }
    ggml_backend_tensor_set(identity, diagonal.data(), 0, ggml_nbytes(identity));

    ctx.model.e_ln_w = scale;
    ctx.model.e_ln_b = bias;
    whisper_layer_encoder layer {};
    layer.attn_ln_0_w = layer.mlp_ln_w = scale;
    layer.attn_k_w = layer.attn_v_w = layer.attn_ln_1_w = identity;
    // Uniform attention scores make any unmasked padding change the output.
    layer.attn_q_w = layer.mlp_0_w = layer.mlp_1_w = zero;
    layer.attn_ln_0_b = layer.attn_q_b = layer.attn_v_b = layer.attn_ln_1_b = bias;
    layer.mlp_ln_b = layer.mlp_0_b = layer.mlp_1_b = bias;
    ctx.model.layers_encoder.assign(layers, layer);

    whisper_set_encoder_KQ_mask(rectangular_mask, 3);
    check_mask(rectangular_mask, 3);

    // Exercise the same encoder initialization that selects the padded path
    // for real Whisper states. Metal itself reports expected tensor support.
    const auto original_params = ctx.params;
    auto check_init = [&](ggml_backend_t primary, bool flash_attn, bool expected) {
        ctx.params.use_gpu = primary != backend.get();
        ctx.params.flash_attn = flash_attn;
        whisper_state initial;
        initial.backends.push_back(primary);
        if (ctx.params.use_gpu) {
            initial.backends.push_back(backend.get());
        }
        initial.exp_n_audio_ctx = unaligned;
        initial.embd_conv = init_input;
        GGML_ASSERT(whisper_kv_cache_init(initial.kv_pad, primary, ctx.itype, width, 1, aligned));
        ggml_backend_buffer_ptr buffer { initial.kv_pad.buffer };
        GGML_ASSERT(whisper_init_encoder(ctx, initial));
        ggml_backend_sched_ptr schedule { initial.sched_encode.sched };
        GGML_ASSERT(initial.align_encoder_kv == expected);
    };
    check_init(backend.get(), true, false);
    std::puts("Whisper encoder initialization: CPU padding disabled");

    ggml_backend_ptr metal;
    if (auto * reg = ggml_backend_reg_by_name("MTL"); reg && ggml_backend_reg_dev_count(reg) > 0) {
        metal.reset(ggml_backend_dev_init(ggml_backend_reg_dev_get(reg, 0), nullptr));
    }
    if (metal) {
        auto * device = ggml_backend_get_device(metal.get());
        ggml_context_ptr probe { ggml_init({ 3*ggml_tensor_overhead(), nullptr, true }) };
        GGML_ASSERT(probe);
        auto * a = ggml_new_tensor_2d(probe.get(), GGML_TYPE_F16, width, 64);
        auto * b = ggml_new_tensor_2d(probe.get(), GGML_TYPE_F32, width, 64);
        auto * matmul = ggml_mul_mat(probe.get(), a, b);
        GGML_ASSERT(ggml_prec_set_src(matmul, GGML_PREC_BF16, 1));
        const bool tensor_support = ggml_backend_dev_supports_op(device, matmul);
        check_init(metal.get(), true, tensor_support);
        check_init(metal.get(), false, false);
        std::printf("Whisper encoder initialization: Metal tensor support %s\n",
                tensor_support ? "enabled" : "disabled");
    } else {
        std::puts("Whisper encoder initialization: Metal unavailable, checked CPU fallback");
    }
    ctx.params = original_params;

    whisper_state state;
    GGML_ASSERT(whisper_kv_cache_init(state.kv_pad, backend.get(), ctx.itype, width, 1, aligned));
    ggml_backend_buffer_ptr kv_buffer { state.kv_pad.buffer };
    ggml_backend_t cpu = backend.get();
    ggml_backend_sched_ptr sched { ggml_backend_sched_new(&cpu, nullptr, 1, WHISPER_MAX_NODES, false, true) };
    GGML_ASSERT(sched);
    state.sched_encode.meta.resize(ggml_tensor_overhead()*WHISPER_MAX_NODES + ggml_graph_overhead());

    auto encode = [&](int frames, bool allow_padding, int expected_keys) {
        state.exp_n_audio_ctx = frames;
        state.align_encoder_kv = allow_padding;
        ggml_context_ptr input { ggml_init({ ggml_tensor_overhead(), nullptr, true }) };
        GGML_ASSERT(input);
        state.embd_conv = ggml_new_tensor_2d(input.get(), GGML_TYPE_F32, frames, width);
        ggml_backend_buffer_ptr input_buffer { ggml_backend_alloc_ctx_tensors(input.get(), cpu) };
        GGML_ASSERT(input_buffer);

        std::vector<float> features(width*frames);
        for (int i = 0; i < width; ++i) {
            std::fill_n(features.begin() + i*frames, frames, i % 2 ? -1.0f : 1.0f);
        }
        ggml_backend_tensor_set(state.embd_conv, features.data(), 0, ggml_nbytes(state.embd_conv));

        ggml_tensor * mask = nullptr;
        auto * graph = whisper_build_graph_encoder(ctx, state, &mask);
        GGML_ASSERT((mask != nullptr) == (frames != expected_keys));
        if (mask) {
            GGML_ASSERT(mask->type == GGML_TYPE_F16 && mask->ne[0] == expected_keys && mask->ne[1] == frames);
        }
        ggml_tensor * attention = nullptr;
        int attention_layers = 0;
        for (int i = 0; i < ggml_graph_n_nodes(graph); ++i) {
            auto * node = ggml_graph_node(graph, i);
            if (node->op == GGML_OP_FLASH_ATTN_EXT) {
                ++attention_layers;
                GGML_ASSERT(node->src[0]->ne[1] == frames);
                GGML_ASSERT(node->src[1]->ne[1] == expected_keys && node->src[2]->ne[1] == expected_keys);
                GGML_ASSERT(node->src[3] == mask);
                attention = node;
            }
        }
        GGML_ASSERT(attention_layers == layers);
        ggml_set_output(attention);
        GGML_ASSERT(ggml_backend_sched_alloc_graph(sched.get(), graph));
        whisper_set_encoder_KQ_mask(mask, frames);
        if (mask) {
            check_mask(mask, frames);
        }
        GGML_ASSERT(ggml_backend_sched_graph_compute(sched.get(), graph) == GGML_STATUS_SUCCESS);
        std::vector<float> output(ggml_nelements(attention));
        ggml_backend_tensor_get(attention, output.data(), 0, ggml_nbytes(attention));
        ggml_backend_sched_reset(sched.get());
        return output;
    };

    const auto reference = encode(unaligned, false, unaligned);
    encode(767, true, 767);
    encode(aligned, true, aligned);

    // Poison the extra rows to detect reads of stale data after a shrink.
    const size_t offset = unaligned*width*sizeof(ggml_fp16_t);
    std::vector<ggml_fp16_t> tail((aligned - unaligned)*width, ggml_fp32_to_fp16(NAN));
    for (auto * tensor : { state.kv_pad.k, state.kv_pad.v }) {
        ggml_backend_tensor_set(tensor, tail.data(), offset, tail.size()*sizeof(tail[0]));
    }
    const auto padded = encode(unaligned, true, aligned);
    GGML_ASSERT(reference.size() == padded.size() && std::fabs(reference.front()) > 0.5f);
    for (size_t i = 0; i < padded.size(); ++i) {
        GGML_ASSERT(std::fabs(padded[i] - reference[i]) <= 1e-4f);
    }
    for (auto * tensor : { state.kv_pad.k, state.kv_pad.v }) {
        ggml_backend_tensor_get(tensor, tail.data(), offset, tail.size()*sizeof(tail[0]));
        GGML_ASSERT(std::all_of(tail.begin(), tail.end(), [](ggml_fp16_t value) { return value == 0; }));
    }
    std::puts("Whisper encoder attention: padded and unpadded graphs passed");
}

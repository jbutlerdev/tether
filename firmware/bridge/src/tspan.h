// tspan.h — std::span compatibility shim for the meshtastic-stack build.
//
// The proven meshtastic recipe pins platformio/toolchain-gccarmnoneeabi
// @~1.90301.0 (GCC 9.3), whose libstdc++ predates C++20 <span>
// (__cpp_lib_span is not defined there). The bridge sources are written
// against std::span, so on toolchains that DO have it we alias
// tether::span to std::span, and on GCC 9.3 we provide a minimal
// drop-in covering exactly the operations the bridge uses:
//   - construction from (pointer, size)
//   - data(), size(), begin(), end(), operator[]
//
// std::optional (used by frame.h/lora.h) is available in GCC 9.3 and
// needs no shim.

#pragma once

#include <cstddef>

#if defined(__has_include)
#if __has_include(<span>) && (__cplusplus >= 202002L)
#define TETHER_HAVE_STD_SPAN 1
#else
#define TETHER_HAVE_STD_SPAN 0
#endif
#else
#define TETHER_HAVE_STD_SPAN 0
#endif

#if TETHER_HAVE_STD_SPAN

#include <span>

namespace tether {
template <class T> using span = std::span<T>;
} // namespace tether

#else // Minimal polyfill -------------------------------------------------

#include <cassert>
#include <type_traits>

namespace tether {

// Minimal contiguous view over [data, data+size). Non-owning. Satisfies
// every use site in the bridge (frame.*, serial_link.*, lora*, main).
template <class T> class span {
public:
  using element_type = T;
  using value_type = std::remove_cv_t<T>;
  using pointer = T *;
  using const_pointer = const T *;
  using reference = T &;
  using iterator = T *;
  using size_type = std::size_t;

  constexpr span() noexcept = default;

  constexpr span(pointer data, size_type size) noexcept
      : data_(data), size_(size) {}

  // Mirror std::span's container constructor: any lvalue container with
  // data()/size() convertible to T* (e.g. std::vector<uint8_t>, used by
  // serial_link.cpp: radio_->Transmit(f.payload)).
  template <class Container,
            class = typename std::enable_if<
                !std::is_array<Container>::value &&
                std::is_convertible<
                    decltype(std::declval<Container &>().data()),
                    pointer>::value>::type>
  constexpr span(Container &c) : data_(c.data()), size_(c.size()) {}

  constexpr pointer data() const noexcept { return data_; }
  constexpr size_type size() const noexcept { return size_; }
  constexpr bool empty() const noexcept { return size_ == 0; }

  constexpr iterator begin() const noexcept { return data_; }
  constexpr iterator end() const noexcept { return data_ + size_; }

  constexpr reference operator[](size_type idx) const noexcept {
    assert(idx < size_);
    return data_[idx];
  }

private:
  pointer data_ = nullptr;
  size_type size_ = 0;
};

} // namespace tether

#endif // TETHER_HAVE_STD_SPAN

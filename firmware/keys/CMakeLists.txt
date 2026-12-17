cmake_minimum_required(VERSION 3.13)

if(NOT DEFINED PICO_BOARD)
  set(PICO_BOARD waveshare_rp2040_zero CACHE STRING "Board type")
endif()

# pulls in the Pico SDK; must come before project()
include(pico_sdk_import.cmake)

project(keys C CXX ASM)
set(CMAKE_C_STANDARD 11)
set(CMAKE_C_STANDARD_REQUIRED ON)

if(PICO_SDK_VERSION_STRING VERSION_LESS "2.0.0")
  message(FATAL_ERROR "Pico SDK 2.0.0 or later is required, found ${PICO_SDK_VERSION_STRING}")
endif()

pico_sdk_init()

add_executable(keys
  src/main.c
  src/usb_descriptors.c
  core/keys_core.c
  core/keys_frame.c
)

target_include_directories(keys PRIVATE
  ${CMAKE_CURRENT_LIST_DIR}/src
  ${CMAKE_CURRENT_LIST_DIR}/core
)

target_compile_options(keys PRIVATE -Wall -Wextra)

target_link_libraries(keys PRIVATE
  pico_stdlib
  hardware_uart
  hardware_irq
  hardware_watchdog
  tinyusb_device
)

# no stdio on either carrier; UART0 belongs to the protocol
pico_enable_stdio_usb(keys 0)
pico_enable_stdio_uart(keys 0)

pico_add_extra_outputs(keys)

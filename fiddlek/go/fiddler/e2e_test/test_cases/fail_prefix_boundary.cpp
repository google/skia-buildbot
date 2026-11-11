#include <fcntl.h>
#include <iostream>
#include <unistd.h>

void draw(void* canvas) {
    // /proc/self/stat is in readonlyAllowedPrefixes, while /proc/self/statm is not.
    // Without path-component boundary checks, strings.HasPrefix("/proc/self/statm", "/proc/self/stat")
    // erroneously allows opening /proc/self/statm.
    int fd = open("/proc/self/statm", O_RDONLY);
    if (fd < 0) {
        std::cout << "DENIED" << std::endl;
        return;
    }
    std::cout << "BYPASS SUCCESS (prefix boundary)" << std::endl;
    close(fd);
}

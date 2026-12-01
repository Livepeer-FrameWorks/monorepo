/*
 * Stand-in for MistController in the takeover tests. It copies the process
 * model of mistserver src/controller/controller.cpp: a parent that starts one
 * child, passes SIGUSR1 on to it, and replaces its own program with the
 * installed MistController when the child exits with code 42. The child
 * answers every HTTP request with an authorized api2 reply.
 *
 * Build with -DBUILD="\"<n>\"", so that each build is a different program.
 *
 * Environment:
 *   STANDIN_STATE  directory for the files below
 *   STANDIN_PORT   port on 127.0.0.1 for the API
 *
 * Files in STANDIN_STATE:
 *   events  one line per SIGUSR1 that the parent received: "<build> <pid>"
 *   refuse  while this exists, the child ignores a reload
 *   delay   the seconds that the child waits before it exits for a reload
 */
#include <arpa/inet.h>
#include <errno.h>
#include <fcntl.h>
#include <limits.h>
#include <netinet/in.h>
#include <poll.h>
#include <signal.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/socket.h>
#include <sys/wait.h>
#include <time.h>
#include <unistd.h>

static volatile sig_atomic_t reload_requested;
static volatile sig_atomic_t stop_requested;
static int events_fd = -1;
static char event[64];
static size_t event_length;

static void on_parent_reload(int signum){
  int saved = errno;
  (void)signum;
  reload_requested = 1;
  if (write(events_fd, event, event_length) < 0){_exit(3);}
  errno = saved;
}

static void on_child_reload(int signum){
  (void)signum;
  reload_requested = 1;
}

static void on_stop(int signum){
  (void)signum;
  stop_requested = 1;
}

static void handle(int signum, void (*handler)(int)){
  struct sigaction action;
  memset(&action, 0, sizeof(action));
  action.sa_handler = handler;
  sigemptyset(&action.sa_mask);
  sigaction(signum, &action, NULL);
}

static void state_path(char *path, size_t size, const char *name){
  snprintf(path, size, "%s/%s", getenv("STANDIN_STATE"), name);
}

static int reload_delay(void){
  char path[PATH_MAX];
  int seconds = 0;
  state_path(path, sizeof(path), "delay");
  FILE *file = fopen(path, "r");
  if (!file){return 0;}
  if (fscanf(file, "%d", &seconds) != 1){seconds = 0;}
  fclose(file);
  return seconds;
}

static void serve(int listener){
  static const char reply[] = "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\n"
                              "Content-Length: 29\r\nConnection: close\r\n\r\n"
                              "{\"authorize\":{\"status\":\"OK\"}}";
  char request[4096];
  struct pollfd poller = {.fd = listener, .events = POLLIN};
  if (poll(&poller, 1, 100) <= 0){return;}
  int client = accept(listener, NULL, NULL);
  if (client < 0){return;}
  if (read(client, request, sizeof(request)) > 0){
    if (write(client, reply, sizeof(reply) - 1) < 0){perror("reply");}
  }
  close(client);
}

static int run_child(void){
  char refuse[PATH_MAX];
  time_t exit_at = 0;
  int reuse = 1;
  struct sockaddr_in address;
  signal(SIGPIPE, SIG_IGN);
  handle(SIGUSR1, on_child_reload);
  handle(SIGTERM, on_stop);
  state_path(refuse, sizeof(refuse), "refuse");

  int listener = socket(AF_INET, SOCK_STREAM | SOCK_CLOEXEC, 0);
  setsockopt(listener, SOL_SOCKET, SO_REUSEADDR, &reuse, sizeof(reuse));
  memset(&address, 0, sizeof(address));
  address.sin_family = AF_INET;
  address.sin_port = htons(atoi(getenv("STANDIN_PORT")));
  address.sin_addr.s_addr = htonl(INADDR_LOOPBACK);
  if (bind(listener, (struct sockaddr *)&address, sizeof(address)) || listen(listener, 16)){
    perror("listen");
    return 1;
  }
  while (!stop_requested){
    serve(listener);
    if (exit_at && time(NULL) >= exit_at){return 42;}
    if (!reload_requested){continue;}
    reload_requested = 0;
    if (exit_at || !access(refuse, F_OK)){continue;}
    exit_at = time(NULL) + reload_delay();
  }
  return 0;
}

int main(int argc, char **argv){
  char path[PATH_MAX];
  char self[32];
  (void)argc;
  const char *parent = getenv("CTRL_ATHEIST");
  if (parent && strtol(parent, NULL, 10) == (long)getppid()){return run_child();}

  snprintf(self, sizeof(self), "%ld", (long)getpid());
  setenv("CTRL_ATHEIST", self, 1);
  state_path(path, sizeof(path), "events");
  events_fd = open(path, O_WRONLY | O_APPEND | O_CREAT | O_CLOEXEC, 0666);
  if (events_fd < 0){
    perror(path);
    return 2;
  }
  event_length = snprintf(event, sizeof(event), "%s %ld\n", BUILD, (long)getpid());
  handle(SIGTERM, on_stop);
  handle(SIGUSR1, on_parent_reload);

  while (!stop_requested){
    int status = 0;
    pid_t child = fork();
    if (!child){
      execvp(argv[0], argv);
      _exit(127);
    }
    if (child < 0){return 2;}
    while (waitpid(child, &status, 0) != child && errno == EINTR){
      if (reload_requested){kill(child, SIGUSR1);}
      if (stop_requested){kill(child, SIGTERM);}
    }
    if (stop_requested || (WIFEXITED(status) && WEXITSTATUS(status) == 0)){break;}
    if (WIFEXITED(status) && WEXITSTATUS(status) == 42){
      unsetenv("CTRL_ATHEIST");
      ssize_t length = readlink("/proc/self/exe", path, sizeof(path) - 32);
      if (length <= 0){return 2;}
      path[length] = 0;
      strcpy(strrchr(path, '/') + 1, "MistController");
      execvp(path, argv);
      perror(path);
    }
    reload_requested = 0;
    sleep(1);
  }
  return 0;
}
